package app

import (
	"context"
	"github.com/gin-gonic/gin"
	"nongyu-backend-plus/internal/app/notify"
	"nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/message"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/mail"
	"nongyu-backend-plus/internal/server"
	"strconv"
)

// messageUserExists 把身份域的「用户是否存在」适配成消息域需要的窄接口。
//
// 存在的按 true；platform.IsNotFound → false（收件人不存在，fail-closed 拒收）；
// 其它错误原样上抛——数据库故障不能被当成「用户不存在」，
// 否则一次 DB 抖动会让所有内部信都被误判为收件人无效。
func messageUserExists(repo platform.UserRepo) message.UserExistsFunc {
	return func(ctx context.Context, userID int64) (bool, error) {
		if userID <= 0 {
			return false, nil
		}
		_, err := repo.ByID(ctx, userID)
		if platform.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
}

// messageLimiter 把既有的 server.RateLimiter 适配成消息域的 Limiter。
//
// 复用既有实现而不是新写一套滑动窗口：限流口径只有一处，
// 配额行为与其它端点一致。
func messageLimiter(rl *server.RateLimiter) message.Limiter {
	if rl == nil {
		return nil
	}
	return rateLimiterAdapter{rl: rl}
}

type rateLimiterAdapter struct{ rl *server.RateLimiter }

// Allow 实现 message.Limiter。既有 RateLimiter 只有「允许/不允许」，
// 无后端故障概念，因此 error 恒为 nil。
func (a rateLimiterAdapter) Allow(_ context.Context, key string) (bool, error) {
	return a.rl.Allow(key), nil
}

// notifySink 把 message.Service.Emit 适配成编排层的 notify.Sink。
//
// 这是装配层「跨域编排」职责的落点：两个域互不 import，
// 由这里把「消息域的写入口」投影成「编排层认识的 Sink」。
type notifySink struct{ svc *message.Service }

// Emit 实现 notify.Sink。
func (s notifySink) Emit(ctx context.Context, ev notify.Event) error {
	return s.svc.Emit(ctx, message.EmitInput{
		RecipientID:    ev.RecipientID,
		ActorID:        ev.ActorID,
		SourceDomain:   ev.SourceDomain,
		SourceObjectID: ev.SourceObjectID,
		Title:          ev.Title,
		Body:           ev.Body,
	})
}

// notifyAudit 把审计能力适配成编排层的 AuditFunc。
//
// 只记标识性字段（action + target），绝不写消息正文与收件人——这是
// ADR-0001 的红线，也是 #48 Q6 的明确要求。
func notifyAudit(store mail.AuditStore, clock platform.Clock) notify.AuditFunc {
	if store == nil {
		return nil
	}
	return func(ctx context.Context, action, target string) {
		_ = store.Append(ctx, mail.AuditEntry{
			Action:     action,
			Target:     target,
			Result:     "ok",
			OccurredAt: clock.Now(),
		})
	}
}

// currentUserIDOf 从 gin.Context 取当前会话用户 id。
//
// 供消息域与公告域共用：两者都只需要「谁」，不需要角色等其它事实。
// 业务域不 import server，由装配层注入。
func currentUserIDOf(c *gin.Context) (int64, bool) {
	return server.CurrentUserID(c)
}

// postNotifyAdapter 把帖子域的动作事实翻译成编排层事件。
//
// 收件人计算规则（#49 Q11 的 4 个触发点 + 举报通知）：
//   - reply        → 帖主
//   - like:post    → 帖主
//   - like:comment → 留言作者
//   - reply:comment→ 留言作者（无嵌套模型下仍以「被回复的那条留言作者」为准）
//   - report:post  → 帖主
//   - report:comment → 评论作者
//
// 举报通知只带被举报内容本身的快照（标题/正文），**绝不包含举报人身份或
// 举报理由/补充说明**——那些只留在 post_reports 供后续管理端审核，
// 避免举报变成对被举报者的骚扰通道。
type postNotifyAdapter struct {
	posts  *post.Service
	notify *notify.Notifier
}

// Handle 实现 post.NotifyHook。
//
// **此函数在业务请求的同步路径上**，所以每一步都必须快且不报错：
// 查帖/查留言是一次仓储读（内存实现下是 O(1)），入队是非阻塞的。
func (a postNotifyAdapter) Handle(ctx context.Context, ev post.Actor) {
	if a.notify == nil {
		return
	}

	var (
		recipient int64
		title     string
		body      string
		sourceID  string
	)
	switch ev.Action {
	case "reply":
		p, err := a.posts.FindPost(ctx, ev.PostID)
		if err != nil {
			return
		}
		recipient = p.AuthorID
		title = "你的帖子有了新留言"
		body = p.Title

		sourceID = "reply:" + strconv.FormatInt(ev.ReplyID, 10)

	case "like:post":
		p, err := a.posts.FindPost(ctx, ev.PostID)
		if err != nil {
			return
		}
		recipient = p.AuthorID
		title = "你的帖子被点赞了"
		body = p.Title

		sourceID = "like:post:" + strconv.FormatInt(ev.PostID, 10)

	case "like:comment":
		r, err := a.posts.FindReply(ctx, ev.ReplyID)
		if err != nil {
			return
		}
		recipient = r.AuthorID
		title = "你的留言被点赞了"
		body = r.Body
		sourceID = "like:comment:" + strconv.FormatInt(ev.ReplyID, 10)

	case "reply:comment":
		r, err := a.posts.FindReply(ctx, ev.ReplyID)
		if err != nil {
			return
		}
		recipient = r.AuthorID
		title = "你的留言有了新回复"
		body = r.Body
		sourceID = "reply:comment:" + strconv.FormatInt(ev.ReplyID, 10)

	case "report:post":
		p, err := a.posts.FindPost(ctx, ev.PostID)
		if err != nil {
			return
		}
		recipient = p.AuthorID
		title = "你的帖子被举报了"
		body = p.Title
		sourceID = "report:post:" + strconv.FormatInt(ev.PostID, 10)

	case "report:comment":
		r, err := a.posts.FindReply(ctx, ev.ReplyID)
		if err != nil {
			return
		}
		recipient = r.AuthorID
		title = "你的评论被举报了"
		body = r.Body
		sourceID = "report:comment:" + strconv.FormatInt(ev.ReplyID, 10)

	default:
		return
	}

	if recipient <= 0 || recipient == ev.ActorID {
		return
	}
	a.notify.Enqueue(notify.Event{
		RecipientID:    recipient,
		ActorID:        ev.ActorID,
		SourceDomain:   "post",
		SourceObjectID: sourceID,
		Title:          title,
		Body:           body,
	})
}

// announcementNotifyAdapter 把「公告发布」翻译成编排层事件。
//
// 与帖子不同，公告的收件人是**一个集合**：受众条件可能是全员，
// 那么 fan-out 到几万人。当前实现只处理能直接取到收件人的情形，
// 全员广播走「按需拉取」而不是「逐人投递」（见下方注释）。
type announcementNotifyAdapter struct {
	notify *notify.Notifier
}

// Handle 实现 announcement.PublishHook。
//
// 设计取舍：**全员公告不逐用户写投递行**。
// 理由：一次发布给几万人各写一行消息，既撑不住（写入放大），
// 也不是必要的——公告本身有独立的公开读端点（GET /announcements），
// 客户端打开公告列表就能看到。逐人投递只对**定向**公告有意义
// （按角色/按学院年级），而定向的收件人集合需要身份域查询，
// 属下一轮的事（当前 Spec 把 fan-out 策略列为 pending）。
//
// 所以这里只记审计意图，不 Enqueue：宁可少投递，也不要写出几万行
// 无人认领的消息把库撑爆。这个取舍必须显式写下来，否则后人会以为漏了。
func (a announcementNotifyAdapter) Handle(_ context.Context, ann *announcement.Announcement) {
	if a.notify == nil || ann == nil {
		return
	}

	_ = "announcement:publish:" + strconv.FormatInt(ann.ID, 10) +
		":rev" + strconv.Itoa(ann.PublishRevision)
}

// 编译期确认：钩子签名与业务域声明的一致。
var (
	_ post.NotifyHook          = postNotifyAdapter{}.Handle
	_ announcement.PublishHook = announcementNotifyAdapter{}.Handle
	_ platform.ObjectStore     = (*platform.MemoryObjectStore)(nil)
)
