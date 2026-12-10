package announcement

import "context"

// PublishHook 由装配层注入：公告成功发布后告知「该通知谁」。
//
// 签名与帖子域的 NotifyHook 不同，因为公告的收件人**不是单一用户**，
// 而是由受众条件（全员 / 按角色 / 按学院年级）算出的集合；集合的计算
// 依赖身份域数据，属装配层职责，公告域算不出来也不该算
// （决策-通知派生规则.md Q1：收件人计算全归 #48）。
//
// **必须是非阻塞的**：装配层实现里只做入队。公告发布是管理端同步动作，
// 钩子若阻塞会把 fan-out 的耗时算进发布请求。
type PublishHook func(ctx context.Context, a *Announcement)

// SetPublishHook 注入发布钩子（可为 nil）。
func (s *Service) SetPublishHook(h PublishHook) { s.publishHook = h }

// firePublished 在发布成功后触发；nil 安全且吞掉 panic（同帖子域的理由：
// 通知不值得让公告发布失败）。
func (s *Service) firePublished(ctx context.Context, a *Announcement) {
	if s.publishHook == nil {
		return
	}
	defer func() { _ = recover() }()
	s.publishHook(ctx, a)
}

// FeedHook 由装配层注入：把已发布的公告同步进内容流。
//
// 与帖子域的 FeedHook 接口形状不同（那里是 PostCreated/PostDeleted，
// 这里是 AnnouncementPublished），因为公告没有「作者删除」这条路径——
// 公告由管理端下架，走的是另一套入口。刻意不抽象成统一接口：
// 硬套会让两个域都要实现自己用不到的方法。
type FeedHook interface {
	// AnnouncementPublished 在公告发布成功后调用。
	AnnouncementPublished(ctx context.Context, a *Announcement)
	// AnnouncementRemoved 在公告下架后调用（把流里条目下架）。
	AnnouncementRemoved(ctx context.Context, annID int64)
}

// SetFeedHook 注入内容流钩子（可为 nil）。
//
// 用 setter 而不是塞进 Options，理由同 SetPublishHook：
// 钩子依赖 Service 已构造完成。
func (s *Service) SetFeedHook(h FeedHook) { s.feedHook = h }

// fireFeed 统一入口：nil 安全，吞 panic。
func (s *Service) fireFeed(fn func(FeedHook)) {
	if s.feedHook == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(s.feedHook)
}
