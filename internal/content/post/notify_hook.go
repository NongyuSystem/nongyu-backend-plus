package post

import (
	"context"
	"time"

	"nongyu-backend-plus/internal/content"
)

// Actor 是一次「动作已发生」的窄事件，供装配层派生通知。
//
// 为什么由帖子域定义、而不是直接调 app/notify：
// README 架构约束第 1 条禁止业务域之间互相 import，装配层 orchestrates；
// 帖子域若 import app/notify 就成了「域依赖装配层」的反向依赖。
// 所以这里只声明「发生了什么」，由装配层把它翻译成 notify.Event。
//
// 这个接口刻意只有三个字段：动作、靶子、动作人。任何与通知文案、
// 收件人计算相关的东西都**不进**业务域——那是编排层与消息域的职责
// （决策-通知派生规则.md Q2）。
type Actor struct {
	// Action 是动作标识，取值与幂等键一致：
	//   "reply"         → 帖子被回复
	//   "like:post"     → 帖子被点赞
	//   "like:comment"  → 留言被点赞
	//   "reply:comment" → 留言被回复（无嵌套模型下表现为「同帖再来一条留言」）
	//   "report:post"   → 帖子被举报
	//   "report:comment"→ 评论被举报
	Action string
	// ActorID 是触发动作的人；编排层据此过滤「发给自己」。
	ActorID int64
	// PostID 与 ReplyID 至少一个非零，标识靶子。
	PostID  int64
	ReplyID int64
}

// NotifyHook 由装配层注入：接收「动作已发生」的事实。
//
// **必须是非阻塞的**：实现里只应做 Enqueue 这类 O(1) 操作。
// 业务域在事务提交后同步调用它，所以钩子如果阻塞（等 IO、等锁），
// 就会把通知的失败传导成发帖失败——这违反「通知是旁路」的红线
// （决策-通知派生规则.md Q3）。
//
// 允许为 nil（未装配通知能力时），调用方必须先判空。
type NotifyHook func(ctx context.Context, ev Actor)

// SetNotifyHook 注入通知钩子。
//
// 用 setter 而不是塞进 Options：钩子依赖 Service 自身（装配层要先建 Service
// 才能建 notifier 的 Sink），构造期循环无法解开。装配层在两者都建好后调用一次。
func (s *Service) SetNotifyHook(h NotifyHook) { s.notify = h }

// FeedEvent 是「帖子已创建」的事实，供装配层同步进内容流。
//
// 与 Actor 分开定义而不是复用：Actor 表达「一个动作要产生通知」，
// FeedEvent 表达「一条内容应该出现在流里」。两者字段与语义都不同
// （流需要标题/正文/发布时间，通知需要动作与靶子），
// 强行合并会让两个消费方都被迫读自己不关心的字段。
type FeedEvent struct {
	ID int64
	// AuthorID 是作者的用户 ID。
	//
	// 帖子域只存 ID 不查用户表（域之间不互相 import），
	// 展示名由装配层按此 ID 解析。
	//
	// **刻意不提供 AuthorName 字段**：展示名必须走 nickname，
	// 而 nickname 的读取与「绝不用真名」的回退规则属于编排层职责。
	// 如果这里留一个名字字段，很容易有人塞真实姓名进来。
	AuthorID int64
	Title    string
	Body     string
	// Anonymous 表示该帖匿名发布：装配层解析展示名时应输出「匿名用户」，
	// 不要按 AuthorID 去查 nickname。
	//
	// 必须带这个标记：否则帖子在 /posts 里是匿名的，到了 /feed
	// 又把昵称显示出来，同一内容两处口径不一致。
	Anonymous   bool
	PublishedAt time.Time
}

// FeedHook 由装配层注入：接收「帖子已创建/已删除」的事实。
//
// 必须非阻塞：它在写事务提交后同步调用。进流失败**不应**让发帖失败——
// 那是旁路能力（与通知同一条红线，见决策-通知派生规则.md Q3）。
type FeedHook interface {
	// PostCreated 在帖子创建成功后调用。
	PostCreated(ctx context.Context, ev FeedEvent)
	// PostDeleted 在帖子被删除后调用（把流里的条目下架）。
	PostDeleted(ctx context.Context, postID int64)
}

// SetFeedHook 注入内容流钩子。允许为 nil。
func (s *Service) SetFeedHook(h FeedHook) { s.feedHook = h }

// FeedMetricsHook 由装配层注入：在帖子互动计数发生变化时把最新 Metrics 同步给信息流。
//
// 旁路能力：由 fireFeedMetrics 统一调用并兜底 recover，失败或 panic 不影响主流程。
type FeedMetricsHook func(ctx context.Context, postID int64, m content.Metrics)

// SetFeedMetricsHook 注入内容流互动计数同步钩子。允许为 nil。
func (s *Service) SetFeedMetricsHook(h FeedMetricsHook) { s.feedMetricsHook = h }

// fireFeedMetrics 是内部统一入口：nil 安全，且吞掉钩子里的 panic。
func (s *Service) fireFeedMetrics(ctx context.Context, postID int64, m content.Metrics) {
	if s.feedMetricsHook == nil {
		return
	}
	defer func() { _ = recover() }()
	s.feedMetricsHook(ctx, postID, m)
}

// fireFeed 是内部统一入口：nil 安全，且吞掉钩子里的 panic。
//
// 与 fire 同样兜一层 recover：钩子 panic 会连带把发帖请求打挂，
// 而进流不值得让主业务失败。
func (s *Service) fireFeed(fn func(FeedHook)) {
	if s.feedHook == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(s.feedHook)
}

// fire 是内部统一入口：nil 安全，且吞掉钩子里的 panic。
//
// 为什么还要 recover：钩子是同进程代码，它 panic 会连带把发帖请求打挂。
// 通知不值得让主业务失败，所以这里兜一层——真正的实现不该 panic，
// 但「不该」不等于「不会」。
func (s *Service) fire(ctx context.Context, ev Actor) {
	if s.notify == nil {
		return
	}
	defer func() { _ = recover() }()
	s.notify(ctx, ev)
}
