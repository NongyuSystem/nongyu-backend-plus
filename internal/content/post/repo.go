package post

import (
	"context"
	"time"
)

// Repo 是帖子的持久化接口。
//
// 接口在域内、实现放本域 store/ 子包（README 架构约束第 4 条）。
// 归属（谁能改/删）与编辑窗口在**服务层**判定，repo 不做权限过滤——
// 否则「谁是作者」这种领域判断会泄进存储层。
type Repo interface {
	// Create 插入一条帖子并回填 ID。
	Create(ctx context.Context, p *Post) error
	// Update 按 ID 覆盖可写字段（标题/正文/附件/EditedAt/UpdatedAt）。
	Update(ctx context.Context, p *Post) error
	// FindByID 取一条（含已软删，供归属与编辑窗口判定）；不存在返回 not_found。
	FindByID(ctx context.Context, id int64) (*Post, error)

	// FindByAttachmentKey 返回 attachments 里含该 key 的**未软删**帖子（含各种审核状态）。
	//
	// 附件下载鉴权用：一个 key 可能被同一作者挂到多条帖子上（归属登记允许），
	// 由服务层判定「有没有一条对当前用户可见 / 当前用户是作者」。
	// 只返回未软删行——软删帖的附件不该再能被下载（哪怕作者也不行）。
	FindByAttachmentKey(ctx context.Context, key string) ([]*Post, error)
	// List 按 board 过滤（零值表示不过滤）+ publishedAt 倒序 + 游标分页，
	// 只返回未软删的行。读者侧用它。
	List(ctx context.Context, board Board, after PageCursor, limit int) ([]*Post, error)

	// ListHot 按 board 过滤（零值表示不过滤）+ hotScore 倒序、publishedAt 倒序、id 倒序 + 游标分页，
	// 只返回未软删的行。
	ListHot(ctx context.Context, board Board, after HotCursor, limit int) ([]*Post, error)

	// IncrementClick 对未软删帖子 click_count+1 并重算 hot_score，返回更新后的行；
	// 不存在或已软删返回 apperr.CodeNotFound。
	IncrementClick(ctx context.Context, id int64, now time.Time) (*Post, error)

	// RecomputeHotScores 重算 published_at >= now - window 的未删帖 hot_score，返回更新行数；
	// PG 实现同时从 post_reactions/post_replies 对账校准 like_count/favorite_count/reply_count。
	RecomputeHotScores(ctx context.Context, now time.Time, window time.Duration) (int64, error)

	// ListAll 是管理端列表：跨板块、与 List 同排序与游标口径。
	//
	// status 为空表示不过滤（管理端要看全量）；非空时只看该状态。
	// 允许的取值是 StatusPublished / StatusPending / StatusRejected。
	//
	// 为什么用参数而不是另立 ListPending 这样的方法：
	// 读者侧的 ListByAuthor 之所以单列，是因为「传 0 看到全站」是越权；
	// 而这里调用方**本来就是管理端**，已经看过全站了，按状态筛选
	// 只是在缩小范围，不存在越权风险。参数化更自然。
	ListAll(ctx context.Context, after PageCursor, limit int, status string) ([]*Post, error)

	// ListByAuthor 返回某作者自己的帖子（「我的帖子」），与 List 同排序、
	// 同游标、同「只返回未软删」口径；board 为空表示跨板块。
	//
	// 为什么单列方法而不是给 List 加 authorID 参数（传 0 表示不按作者过滤）：
	// 参数化之后，「传 0 意外看到全站帖子」就成了一次静默越权——而 mine 是
	// 用户可见的隐私边界。方法名把「这是谁的列表」写进签名，调用方不可能
	// 因为漏传参数而越界。
	ListByAuthor(ctx context.Context, authorID int64, board Board, after PageCursor, limit int) ([]*Post, error)

	// ListPublicByAuthor 返回某作者的**公开**帖子（别人看他的主页用）
	// （2026-12-14）。
	//
	// 与 ListByAuthor 的区别（这是隐私边界，不是画蛇添足）：
	//   - ListByAuthor（我的帖子）：作者本人看自己，含待审/已拒、含匿名帖；
	//   - ListPublicByAuthor（他的主页）：别人看，只要 published 且
	//     **非匿名**——匿名帖对外不展示作者，所以不能出现在「某人的帖子」里。
	//
	// 单列方法而不是给 ListByAuthor 加参数：这几个条件是**隐私判定**，
	// 写在方法名里调用方无法漏传（传错就直接越权）。
	ListPublicByAuthor(ctx context.Context, authorID int64, board Board, after PageCursor, limit int) ([]*Post, error)

	// AuthorPublicStats 返回某作者**公开帖子**的互动总量（2026-12-14）。
	//
	// 只统计 published 且非匿名帖：匿名帖若计入，别人看他的统计数字
	// 就能反推出「他匿名发了东西」，等于把匿名揭开。
	AuthorPublicStats(ctx context.Context, authorID int64) (AuthorStats, error)
	// MarkDeleted 软删帖子（幂等）。
	MarkDeleted(ctx context.Context, id int64, at time.Time) error

	// SetStatus 修改帖子状态（审核放行/拒绝用）。
	//
	// 单独一个方法而不是复用 Update：Update 覆盖的是标题/正文/附件，
	// 状态是**审核语义**，与内容编辑是两件事。混在一起会让
	// 「编辑帖子时不小心把状态重置」这类 bug 有机可乘。
	//
	// reason 是审核说明（2026-12-15 新增）。语义：
	//   - 空串：**不改**原有的 moderation_reason（管理员只是改状态）；
	//   - 非空：覆盖写入。
	//
	// 为什么空串表示「不改」而不是「清空」：管理员放行一条帖子时不该
	// 顺手把「当初为什么被拦」的原因抹掉——那是事后追溯的依据。
	// 真要清空由作者改内容重跑审核（那时命中与否会自然覆盖）。
	//
	// 不存在或已软删返回 apperr.CodeNotFound。
	SetStatus(ctx context.Context, id int64, status, reason string) error

	// ListByDetail 按 detail 里的字段精确匹配（供「查某老师的评价」这类专用接口）。
	//
	//   - board 非空时限定类型（评价查询会传 teacher_review / course_review）；
	//   - match 是「字段名 → 期望值」，全部条件都要满足（AND）；
	//   - 值按**字符串精确匹配**（大小写不敏感），不做模糊。
	//
	// 为什么单列一个方法而不是给 List 加参数：detail 的键来自规则表，
	// 是**数据**而不是编译期已知的字段名。用 map 传条件让新增筛选项
	// 不需要改接口；但「哪些键允许用来过滤」由服务层白名单控制，
	// 否则调用方可以拿 detail 里任意键做筛选（等于把内部结构暴露成 API）。
	ListByDetail(ctx context.Context, board Board, match map[string]string, after PageCursor, limit int) ([]*Post, error)

	// CreateReply 插入一条留言并回填 ID。
	CreateReply(ctx context.Context, r *Reply) error
	// ListReplies 返回某帖下未软删的留言，publishedAt 升序（先来先看）。
	ListReplies(ctx context.Context, postID int64, limit int) ([]*Reply, error)
	// FindReplyByID 取一条留言（含已软删），供靶子校验与归属判定。
	FindReplyByID(ctx context.Context, id int64) (*Reply, error)
	// MarkReplyDeleted 软删一条留言（幂等）。
	//
	// 只改 deleted_at，不删行：点赞等反应记录以 target_id 引用它，
	// 硬删会留下悬空引用。读路径（ListReplies / 点赞校验）已经会跳过已删行。
	MarkReplyDeleted(ctx context.Context, id int64, at time.Time) error
	// MarkRepliesDeletedByPost 把某帖下**全部未删留言**软删（管理端删帖时级联）。
	//
	// 为什么不用逐条 FindReplyByID + MarkReplyDeleted：
	// 那是 N+1 次往返，且中间失败会留下「帖子删了、评论还在」的半状态。
	// 一条 UPDATE 是原子的。
	MarkRepliesDeletedByPost(ctx context.Context, postID int64, at time.Time) error

	// AddReaction 建立一条点赞/收藏。同键已存在时返回 created=false（幂等 no-op）。
	AddReaction(ctx context.Context, r *Reaction) (created bool, err error)
	// RemoveReaction 删除一条点赞/收藏。不存在时返回 removed=false（幂等）。
	//
	// 参数顺序与 AddReaction 的字段次序保持一致（靶子 → 反应 → 用户），
	// 避免调用方在四个相邻参数间搞错 targetID 与 userID。
	RemoveReaction(ctx context.Context, tt TargetType, targetID int64, rt ReactionKind, userID int64) (removed bool, err error)
	// ReactionCounts 返回某靶子的点赞数、收藏数。
	ReactionCounts(ctx context.Context, tt TargetType, targetID int64) (likes, favorites int, err error)
	// HasReaction 判断某用户是否对某靶子有某反应。参数顺序同 RemoveReaction。
	HasReaction(ctx context.Context, tt TargetType, targetID int64, rt ReactionKind, userID int64) (bool, error)

	// ReceivedSummary 汇总某作者名下未软删帖子收到的他人点赞/收藏（今日与累计）
	// 及按 (user_id, anonymous) 聚合的关注者列表。
	ReceivedSummary(ctx context.Context, authorID int64, todayStart time.Time, maxWatchers int) (ReceivedSummary, error)

	// ListReceivedInteractions 分页列出某作者名下未软删帖子收到的他人点赞/收藏明细。
	// kind 为空串表示不过滤（like 与 favorite 均返回），否则只取对应反应。
	// 排序按 (created_at DESC, id DESC)。
	ListReceivedInteractions(ctx context.Context, authorID int64, kind ReactionKind, after InteractionCursor, limit int) ([]ReceivedInteractionRow, error)

	// ListMyReactions 分页列出 currentUser 发起的帖子点赞/收藏（含自己的匿名反应）。
	// kind 为空串表示 like 与 favorite 均返回；只取关联帖子未软删的行。
	// 排序按 (created_at DESC, id DESC)。
	ListMyReactions(ctx context.Context, userID int64, kind ReactionKind, after InteractionCursor, limit int) ([]MyReactionRow, error)

	// ListMyComments 分页列出 currentUser 发表且未软删的评论，只取关联帖子未软删的行。
	// 同时现算每条评论的评论点赞数与「我是否赞过」，排序按 (published_at DESC, id DESC)。
	ListMyComments(ctx context.Context, authorID int64, after InteractionCursor, limit int) ([]MyCommentRow, error)

	// AddReport 记录一条用户举报（帖子或评论）。
	// 同一举报人对同一靶子（targetType + targetID）已举报过时返回 created=false（幂等 no-op）。
	AddReport(ctx context.Context, r *Report) (created bool, err error)
}

// PageCursor 是帖子列表的游标。
//
// 排序键 (publishedAt, id) 二元组：发布时间倒序，同刻 ID 大的在前。
// 带 ID 兜底，避免同一微秒内多条被跳过或重复。
type PageCursor struct {
	PublishedAt time.Time
	ID          int64
}

// Zero 判断游标是否为零值（从最新开始）。
func (c PageCursor) Zero() bool { return c.ID == 0 && c.PublishedAt.IsZero() }

// LessForOrder 判断 a 是否排在 b 之前（发布时间倒序、同刻 ID 倒序）。
//
// 导出供 store 实现复用：排序是领域约定，内存实现与将来的 PG 实现
// 必须同一判据，不许各写一遍。
func LessForOrder(a, b *Post) bool {
	if !a.PublishedAt.Equal(b.PublishedAt) {
		return a.PublishedAt.After(b.PublishedAt)
	}
	return a.ID > b.ID
}

// AfterCursor 判断 a 是否严格排在游标之后。
func AfterCursor(a *Post, c PageCursor) bool {
	if c.Zero() {
		return true
	}
	if !a.PublishedAt.Equal(c.PublishedAt) {
		return a.PublishedAt.Before(c.PublishedAt)
	}
	return a.ID < c.ID
}
