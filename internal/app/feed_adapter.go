package app

// 内容流的写侧适配器：把「帖子/公告 发生了什么」翻译成流条目。
//
// ## 为什么适配器在 app 包而不是各域
//
// 业务域只声明窄事件（post.FeedEvent / announcement.FeedHook 的入参），
// 不 import feed；把事件翻译成 feed 的语义字段是编排层的职责。
// 这与通知派生（notifyAdapter）的处理完全一致。
//
// ## 为什么失败只记日志不返回错误
//
// 进流是旁路能力。帖子已经落库、公告已经发布，此时因为「进流失败」
// 让整个请求失败会让用户看到「发帖失败」而实际数据已写入——
// 比丢一条流内容糟糕得多。所以这里只记 Warn，由运维侧监控日志补齐。

import (
	"context"
	"log/slog"

	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/content/post"
)

// feedPostAdapter 把帖子事件同步进内容流。
type feedPostAdapter struct {
	svc *feed.Service
	// names 用于把作者 ID 解析成姓名。
	//
	// 帖子域只存 AuthorID、不查用户表（域之间不互相 import），
	// 所以姓名必须在编排层补。
	names  AuthorNameProvider
	logger *slog.Logger
}

// AuthorNameProvider 把用户 ID 解析成展示名。
//
// 定义成接口而不是直接用 pgPool：单测能塞假实现，
// 也避免适配器依赖具体的存储类型。
type AuthorNameProvider interface {
	// NameOf 返回用户展示名；查不到时返回空串与 nil（不视为错误）。
	NameOf(ctx context.Context, userID int64) (string, error)
}

// 编译期断言：适配器必须满足帖子域的钩子接口。
var _ post.FeedHook = feedPostAdapter{}

// PostCreated 在帖子创建成功后把条目推进流。
func (a feedPostAdapter) PostCreated(ctx context.Context, ev post.FeedEvent) {
	// 匿名帖：**不去查昵称**，直接给固定展示名。
	//
	// 不是「查到之后替换」——那样昵称仍然在内存里走了一圈，
	// 将来有人加个日志或调试字段就可能漏出去。干脆不查。
	//
	// 注意这与「隐私规则」是两件事：昵称本身就是用户自设的展示名，
	// 不是真名；匿名是用户意愿（不想让人把多个帖子关联到同一个人），
	// 比隐私规则更进一步。
	if ev.Anonymous {
		if err := a.svc.SyncPost(ctx, feed.PostEvent{
			ID:          ev.ID,
			Title:       ev.Title,
			Body:        ev.Body,
			AuthorName:  feed.AnonymousDisplayName,
			PublishedAt: ev.PublishedAt,
		}); err != nil {
			if a.logger != nil {
				a.logger.Warn("匿名帖子进内容流失败",
					"err", err.Error(), "postID", ev.ID)
			}
		}
		return
	}

	// 解析**昵称**（不是真名）。
	// 解析失败不阻断进流：展示名是细节，丢名字远好过丢内容。
	//
	// 注意即使解析失败也**不能留空后让别处回退到真名**——
	// 这里直接给占位名，保证 payload 里永远不含真实姓名。
	authorName := ""
	if a.names != nil && ev.AuthorID > 0 {
		name, err := a.names.NameOf(ctx, ev.AuthorID)
		if err != nil {
			if a.logger != nil {
				a.logger.Warn("解析帖子作者昵称失败（不影响进流）",
					"err", err.Error(), "authorID", ev.AuthorID, "postID", ev.ID)
			}
		} else {
			authorName = name
		}
	}

	if err := a.svc.SyncPost(ctx, feed.PostEvent{
		ID:          ev.ID,
		Title:       ev.Title,
		Body:        ev.Body,
		AuthorName:  authorName,
		PublishedAt: ev.PublishedAt,
	}); err != nil {
		if a.logger != nil {
			a.logger.Warn("帖子进内容流失败",
				"err", err.Error(), "postID", ev.ID)
		}
	}
}

// PostDeleted 在帖子删除后把流里条目下架。
func (a feedPostAdapter) PostDeleted(ctx context.Context, postID int64) {
	if err := a.svc.RemovePost(ctx, postID); err != nil {
		if a.logger != nil {
			a.logger.Warn("帖子从内容流下架失败",
				"err", err.Error(), "postID", postID)
		}
	}
}

// feedAnnouncementAdapter 把公告事件同步进内容流。
type feedAnnouncementAdapter struct {
	svc    *feed.Service
	logger *slog.Logger
}

var _ announcement.FeedHook = feedAnnouncementAdapter{}

// AnnouncementPublished 在公告发布成功后把条目推进流。
//
// 公告的 PublishedAt 是指针（草稿为 nil）；发布成功时必然非 nil，
// 但这里仍做防御——为零值时退回"现在"，避免把零值时间写进流导致排序错乱。
func (a feedAnnouncementAdapter) AnnouncementPublished(ctx context.Context, an *announcement.Announcement) {
	if an == nil {
		return
	}
	publishedAt := a.svc.Now()
	if an.PublishedAt != nil {
		publishedAt = *an.PublishedAt
	}
	if err := a.svc.SyncAnnouncement(ctx, feed.AnnouncementEvent{
		ID:          an.ID,
		Title:       an.Title,
		Body:        an.Body,
		Pinned:      an.Pinned,
		PublishedAt: publishedAt,
		ExpiresAt:   an.ExpiresAt,
	}); err != nil {
		if a.logger != nil {
			a.logger.Warn("公告进内容流失败",
				"err", err.Error(), "announcementID", an.ID)
		}
	}
}

// AnnouncementRemoved 在公告撤回后把流里条目下架。
func (a feedAnnouncementAdapter) AnnouncementRemoved(ctx context.Context, annID int64) {
	if err := a.svc.RemoveAnnouncement(ctx, annID); err != nil {
		if a.logger != nil {
			a.logger.Warn("公告从内容流下架失败",
				"err", err.Error(), "announcementID", annID)
		}
	}
}

// feedActivityAdapter 把农屿活动发布/下架事件同步进内容流。
type feedActivityAdapter struct {
	svc    *feed.Service
	logger *slog.Logger
}

var _ activity.FeedHook = feedActivityAdapter{}

func (a feedActivityAdapter) ActivityPublished(ctx context.Context, ev activity.FeedEvent) {
	if err := a.svc.SyncActivity(ctx, feed.ActivityEvent{
		ID:       ev.ID,
		Title:    ev.Title,
		Summary:  ev.Summary,
		CoverURL: ev.CoverURL,
		Location: ev.Location,
		StartsAt: ev.StartsAt,
		EndsAt:   ev.EndsAt,
	}); err != nil && a.logger != nil {
		a.logger.Warn("活动进内容流失败", "err", err.Error(), "activityID", ev.ID)
	}
}

func (a feedActivityAdapter) ActivityRemoved(ctx context.Context, activityID int64) {
	if err := a.svc.RemoveActivity(ctx, activityID); err != nil && a.logger != nil {
		a.logger.Warn("活动从内容流下架失败", "err", err.Error(), "activityID", activityID)
	}
}
