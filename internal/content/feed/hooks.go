package feed

// 写侧双写：内容源变更时把条目推入流。
//
// ## 为什么用钩子而不是让各域 import feed
//
// 与 post/notify_hook.go 同一个理由（README 架构约束第 1 条）：
// 业务域之间不互相 import，由装配层编排。
// 所以 post / announcement 只声明「发生了什么」，装配层把它翻译成 feed 条目。
//
// ## 为什么钩子必须是非阻塞且吞 panic
//
// 钩子在业务事务提交后同步调用。如果它阻塞或 panic，就会把
// 「进流失败」传导成「发帖失败」——进流是旁路，不该拖垮主业务。
// 这与通知的处理是同一条红线。

import (
	"context"
	"time"
)

// PostEvent 是帖子域的动作事件（帖子被创建）。
//
// 只放「流需要的最小事实」，文案与展示逻辑不进这里。
type PostEvent struct {
	ID          int64
	Title       string
	Body        string
	AuthorName  string
	PublishedAt time.Time
}

// AnnouncementEvent 是公告域的动作事件。
type AnnouncementEvent struct {
	ID          int64
	Title       string
	Body        string
	Pinned      bool
	PublishedAt time.Time
	ExpiresAt   *time.Time
}

// PostHook 由装配层注入：接收「帖子已创建」的事实。
//
// 允许为 nil（未装配 feed 时），调用方必须先判空。
type PostHook func(ctx context.Context, ev PostEvent)

// AnnouncementHook 由装配层注入：接收「公告已发布」的事实。
type AnnouncementHook func(ctx context.Context, ev AnnouncementEvent)

// Now 返回 Service 注入的当前时刻。
//
// 供装配层的适配器使用：适配器需要「发布时刻为零值时用什么兜底」，
// 而那个时钟应当与 Service 内部一致（测试才能控时）。
func (s *Service) Now() time.Time { return s.now() }

// SyncPost 把一条帖子事件写进流。供装配层在钩子里调用。
//
// 这个方法存在是为了让钩子的实现只有几行：装配层只需
// `feedSvc.SyncPost(ctx, ev)`，不必自己拼 SourceInput。
func (s *Service) SyncPost(ctx context.Context, ev PostEvent) error {
	if ev.ID <= 0 {
		return nil
	}
	it, err := FromPost(ev.ID, ev.Title, ev.Body, "", ev.AuthorName, ev.PublishedAt)
	if err != nil {
		return err
	}
	return s.repo.Upsert(ctx, it)
}

// SyncAnnouncement 把一条公告事件写进流。
func (s *Service) SyncAnnouncement(ctx context.Context, ev AnnouncementEvent) error {
	if ev.ID <= 0 {
		return nil
	}
	it, err := FromAnnouncement(ev.ID, ev.Title, ev.Body, ev.Pinned,
		ev.PublishedAt, ev.ExpiresAt)
	if err != nil {
		return err
	}
	return s.repo.Upsert(ctx, it)
}

// RemovePost / RemoveAnnouncement 在源被删除时把流里的条目下架。
//
// 用软删而不是物理删：用户可能从历史链接点进来，
// 硬删会让它变成 404 而不是「已删除」。
func (s *Service) RemovePost(ctx context.Context, postID int64) error {
	if postID <= 0 {
		return nil
	}
	return s.repo.DeleteBySource(ctx, SourcePost, postID, s.now())
}

// RemoveAnnouncement 下架一条公告。
func (s *Service) RemoveAnnouncement(ctx context.Context, annID int64) error {
	if annID <= 0 {
		return nil
	}
	return s.repo.DeleteBySource(ctx, SourceAnnouncement, annID, s.now())
}

// ActivityEvent 是农屿活动写进流所需的最小字段集。
type ActivityEvent struct {
	ID       int64
	Title    string
	Summary  string
	CoverURL string
	Location string
	StartsAt time.Time
	EndsAt   time.Time
}

// SyncActivity 把一条已发布的活动写进内容流（feed_at = StartsAt，expires_at = EndsAt）。
func (s *Service) SyncActivity(ctx context.Context, ev ActivityEvent) error {
	if ev.ID <= 0 {
		return nil
	}
	var exp *time.Time
	if !ev.EndsAt.IsZero() {
		t := ev.EndsAt
		exp = &t
	}
	it, err := FromActivity(ev.ID, ev.Title, ev.Summary, ev.CoverURL, ev.StartsAt, ev.Location, exp)
	if err != nil {
		return err
	}
	return s.repo.Upsert(ctx, it)
}

// RemoveActivity 下架一条活动。
func (s *Service) RemoveActivity(ctx context.Context, activityID int64) error {
	if activityID <= 0 {
		return nil
	}
	return s.repo.DeleteBySource(ctx, SourceActivity, activityID, s.now())
}
