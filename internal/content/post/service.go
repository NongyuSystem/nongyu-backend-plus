package post

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// Options 是构造 Service 的依赖。
type Options struct {
	// Repo 必填。
	Repo Repo
	// Clock 缺省用真实时钟。
	Clock platform.Clock
	// ObjectStore 可选：为 nil 时详情不返回附件 URL、软删不做对象清理、
	// 上传端点返回 validation_failed（仅测试/骨架期）。
	ObjectStore platform.ObjectStore
	// Cache 可选：帖子列表与详情的短 TTL 缓存。为 nil 时退化为直查（不缓存）。
	Cache Cache
	// Logger 可选：异步清理失败时记日志，为 nil 时丢弃。
	Logger *slog.Logger
	// DetailRules 可选：帖子类型 → 结构化字段规则的映射（数据驱动校验）。
	//
	// 为 nil 时**拒绝所有带 detail 的请求**（fail-closed）而不是放行：
	// 没有规则就无法校验形状，放行等于让 detail 变成任意 JSON 垃圾场。
	// 不配置它的唯一合理场景是「完全不用结构化类型」的部署。
	DetailRules DetailRuleRepo
	// ClickDedup 可选：点击防刷窄接口；为 nil 时不拦截。
	ClickDedup ClickDedup
	// ActorProfiles 可选：批量读取互动用户昵称与头像；为 nil 时降级为占位信息。
	ActorProfiles ActorProfileReader
	// RuleTags 可选：帖子类型的规则标签（post_rule 表）。
	//
	// 带 need_review 标签的类型发帖后**必定待审**（不进公开列表与 feed）；
	// 为 nil 时不强制（仅单测/未配置场景，生产装配会注入）。
	RuleTags PostRuleRepo
}

// ClickDedup 是点击防刷的窄接口（例如基于 Redis SETNX + TTL）。
// 为 nil 时不拦截点击。
type ClickDedup interface {
	AllowClick(ctx context.Context, key string, ttl time.Duration) bool
}

const clickDedupTTL = 10 * time.Minute

// Cache 是帖子域需要的缓存能力。
//
// 只要 Get/Set/Delete 三个方法，避免把整个 RedisCache 的语义泄进业务域，
// 也让测试可以塞一个 map 假件。注入是**可选**的：nil 时 Service 退化为不缓存。
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	Delete(ctx context.Context, keys ...string) error
}

// Service 是帖子业务逻辑。不感知 HTTP，也不直接碰 SQL。
type Service struct {
	// notify 是通知派生的窄钩子（装配层注入，可为 nil）。
	notify NotifyHook
	// feedHook 是「内容流同步」的窄钩子（装配层注入，可为 nil）。
	//
	// 用钩子而不是让帖子域 import feed：与 notify 同一条架构约束
	// （业务域之间不互相 import，由装配层编排）。
	feedHook FeedHook
	// feedMetricsHook 是「内容流互动计数同步」的窄钩子（装配层注入，可为 nil）。
	feedMetricsHook FeedMetricsHook

	repo          Repo
	clock         platform.Clock
	store         platform.ObjectStore
	cache         Cache
	detailRules   DetailRuleRepo
	ruleTags      PostRuleRepo
	clickDedup    ClickDedup
	actorProfiles ActorProfileReader
	logger        *slog.Logger
	// moderator 是发帖的机器审核器。为 nil 时**不审核**（fail-open）：
	// 审核器故障不该让全站发不出帖，漏掉的由 feed 的事后抽样核对兜底。
	moderator Moderator

	// ownership 记录「对象 key → 上传者」的归属，用于附件引用校验与清理判定。
	// 由 New 统一构造，所有 post.New(Options{...}) 调用点无需改动即可获得该能力。
	ownership *AttachmentOwnership

	// listEpoch 是每个板块的列表缓存「代」。写操作只自增对应板块的代，
	// 列表键含代值 → 旧代的所有游标页一次性全部失效，无需枚举游标。
	// 进程内计数，确定性（不依赖时钟），便于测试。
	listEpoch sync.Map // Board -> *atomic.Int64

	// cleanupFailures 累计异步清理失败的对象数（失败只记日志+计数，不阻塞主业务）。
	cleanupFailures atomic.Int64
}

// New 构造 Service。
func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("post: Options.Repo 必填")
	}
	if opts.Clock == nil {
		opts.Clock = platform.NewRealClock()
	}
	return &Service{
		repo: opts.Repo, clock: opts.Clock, store: opts.ObjectStore,
		cache: opts.Cache, logger: opts.Logger,
		detailRules:   opts.DetailRules,
		ruleTags:      opts.RuleTags,
		clickDedup:    opts.ClickDedup,
		actorProfiles: opts.ActorProfiles,
		ownership:     NewAttachmentOwnership(),
	}
}

// ListTypeRules 返回全部已启用类型及其字段规则（含中文映射）。
//
// 给客户端做配置快照：渲染发帖表单、筛选器中文名都靠它。
// 客户端不该自己维护一份 code→中文 的映射——管理员改了后台配置，
// 客户端那份就过期了。
//
// 没配 repo 时返回空列表而不是报错：这是**只读配置**查询，
// 缺配置说明服务没接规则表，客户端回落内置文案即可，不该因此拿 500。
func (s *Service) ListTypeRules(ctx context.Context) ([]TypeRule, error) {
	if s.detailRules == nil {
		return []TypeRule{}, nil
	}
	rules, err := s.detailRules.ListTypeRules(ctx)
	if err != nil {
		return nil, err
	}
	// 保证返回 [] 而不是 null（客户端不用为「没有类型」单独判空）。
	if rules == nil {
		return []TypeRule{}, nil
	}
	return rules, nil
}

// BindModerator 接入机器审核器。未接入时**不审核**（fail-open）。
//
// 为什么是 fail-open：审核器不可用时若拦截，全站都发不出帖——
// 比漏掉几条违规内容严重得多。漏掉的由 feed 的事后抽样核对兜底。
func (s *Service) BindModerator(m Moderator) {
	s.moderator = m
}

// auditModeration 记录一次审核命中（只记日志，不落审计表）。
//
// 为什么不进审计表：审核命中的量级与发帖量同阶，进表会让审计流水
// 被日常噪音淹没。管理员要看命中详情，看帖子本身的 status 与
// moderation_reason 即可。
func (s *Service) auditModeration(_ context.Context, p *Post) {
	if s.logger == nil || p == nil {
		return
	}
	s.logger.Info("帖子机器审核命中，已转待审",
		"postID", p.ID, "authorID", p.AuthorID, "board", string(p.Board))
}

// validateDetailFor 按类型规则校验 detail（数据驱动）。
//
// 规则从 DetailRuleRepo 读；没配 repo 时 fail-closed：
// 带 detail 的请求一律拒，空 detail 放行——「没有规则」不该被理解成
// 「不校验」，那会让 detail 退化成任意 JSON 垃圾场。
//
// 同时承担「类型是否已登记」的判定：规则表只对**已登记且启用**的类型返回行，
// 但「零规则」既可能表示「这类没有专属字段」（feedback）也可能表示
// 「这类根本不存在」。两者必须区分——否则未登记类型会一路走到 PG 才被
// 外键拦下，表现为 500（把客户端的错误说成服务端故障）。
func (s *Service) validateDetailFor(ctx context.Context, board Board, detail map[string]any) (map[string]any, error) {
	if s.detailRules == nil {
		if len(detail) > 0 {
			return nil, apperr.Errorf(apperr.CodeValidationFailed,
				"服务未配置类型字段规则，暂不接受结构化字段")
		}
		return map[string]any{}, nil
	}
	known, err := s.detailRules.KnownType(ctx, board)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, apperr.Errorf(apperr.CodeValidationFailed,
			"帖子类型 %q 未登记或已停用", string(board))
	}
	rules, err := s.detailRules.RulesFor(ctx, board)
	if err != nil {
		return nil, err
	}
	return ValidateDetail(board, detail, rules)
}

// CleanupFailureCount 返回异步附件清理累计失败的对象数（可观测性/测试用）。
func (s *Service) CleanupFailureCount() int64 { return s.cleanupFailures.Load() }

// ---------- 缓存键与失效 ----------

// listCacheKey 含 board + 游标 + 代 + limit（Spec：「键含 board+游标」）。
//
// authorID 也是键的一部分：**这是隐私边界**。若不区分作者，
// A 的「我的帖子」缓存会被 B 命中，B 就看到 A 的私下列表——
// 这比「缓存命中率低」严重得多，所以 authorID 必须进键（0 表示公开列表）。
//
// 同一作者的列表命中的是同一个键，写操作通过 boardEpoch 自增整体失效，
// 所以这里不需要为 mine 单独做失效逻辑。
func listCacheKey(board Board, authorID, epoch int64, after PageCursor, limit int) string {
	return fmt.Sprintf("post:list:%s:a%d:%d:%d:%d:%d",
		board, authorID, epoch, after.PublishedAt.UnixNano(), after.ID, limit)
}

func hotListCacheKey(board Board, epoch int64, after HotCursor, limit int) string {
	return fmt.Sprintf("post:hot:%s:%d:%d:%d:%d:%d",
		board, epoch, math.Float64bits(after.HotScore), after.PublishedAt.UnixNano(), after.ID, limit)
}

func detailCacheKey(id int64) string { return fmt.Sprintf("post:detail:%d", id) }

func (s *Service) boardEpoch(board Board) int64 {
	v, _ := s.listEpoch.LoadOrStore(board, &atomic.Int64{})
	return v.(*atomic.Int64).Load()
}

// invalidateBoard 让某板块的全部列表缓存失效。
//
// Spec 说「写操作删对应 board 键」；由于列表键还含游标，一个板块会有无
// 数个 (board,cursor) 键，无法逐键 Delete。这里改为自增该板块的「代」，
// 列表键含代值，自增后所有旧键自然不可达 —— 等效于一次性删掉该板块的
// 全部列表键，且是 O(1)。短 TTL 兜底回收旧值。
func (s *Service) invalidateBoard(board Board) {
	v, _ := s.listEpoch.LoadOrStore(board, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
	if board != "" {
		all, _ := s.listEpoch.LoadOrStore(Board(""), &atomic.Int64{})
		all.(*atomic.Int64).Add(1)
	}
}

func (s *Service) invalidateAllBoards() {
	s.listEpoch.Range(func(_, v any) bool {
		v.(*atomic.Int64).Add(1)
		return true
	})
}

func (s *Service) invalidateDetail(ctx context.Context, id int64) {
	if s.cache != nil {
		_ = s.cache.Delete(ctx, detailCacheKey(id))
	}
}

// ---------- 入参 ----------

// CreateInput 是发帖入参。
type CreateInput struct {
	Board       string
	Title       string
	Body        string
	Attachments []string
	// Anonymous 为真时对外不展示作者（author_id 仍保留，供管理端追溯
	// 与本人编辑/删除）。
	Anonymous bool
	// Detail 是该类型的结构化字段（形状由规则表决定）。
	// 不需要结构化字段的类型传 nil / 空对象，两者等价。
	Detail map[string]any
}

// UpdateInput 是编辑入参（指针语义：nil 表示不改）。
type UpdateInput struct {
	Title       *string
	Body        *string
	Attachments *[]string
	// Detail 为 nil 表示不改；传空 map 表示**清空**（对不需要字段的类型）。
	Detail map[string]any
}

// ListResult 是一次列表返回。
type ListResult struct {
	Items []*Post
	Next  *PageCursor
}

// HotListResult 是按热度排序的一次列表返回。
type HotListResult struct {
	Items []*Post
	Next  *HotCursor
}

// Detail 是一条帖子的详情（服务层产物，附件 URL 已按短 TTL 现签）。
type Detail struct {
	Post           *Post
	Replies        []*Reply
	AttachmentURLs []string
}

// ReactionState 是某用户对某靶子的反应状态（不缓存，逐请求现算）。
type ReactionState struct {
	LikedByMe     bool `json:"likedByMe"`
	FavoritedByMe bool `json:"favoritedByMe"`
}

// ---------- 写操作 ----------

// Create 发一条帖子。
func (s *Service) Create(ctx context.Context, authorID int64, in CreateInput) (*Post, error) {
	if authorID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	board, err := ValidateBoard(in.Board)
	if err != nil {
		return nil, err
	}
	if err := ValidateText("标题", in.Title, MaxTitleLen); err != nil {
		return nil, err
	}
	if err := ValidateText("正文", in.Body, MaxBodyLen); err != nil {
		return nil, err
	}
	if err := ValidateAttachments(in.Attachments); err != nil {
		return nil, err
	}
	// 归属校验（安全）：每个附件 key 必须是「当前用户自己上传且已登记」的。
	// 纯函数 ValidateAttachments 只校验前缀，挡不住「引用他人对象 key + 删自己帖
	// 清掉他人附件」的越权破坏，故这里在落库前补一道 owner==actorID 判定。
	if err := s.ownership.ValidateOwned(in.Attachments, authorID); err != nil {
		return nil, err
	}
	// 结构化字段：按类型规则校验并规范化（未声明字段会被剔除）。
	detail, err := s.validateDetailFor(ctx, board, in.Detail)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()

	// 机器审核：命中则存为待审（不对外可见，作者仍能看到）。
	//
	// 放在这里而不是 handler：审核是业务规则，不是 HTTP 层职责；
	// 且将来若有别的发帖入口（导入、活动同步）也会自动受保护。
	//
	// moderateOrPublish 在审核器为 nil 时放行（fail-open）——
	// 审核器故障不该让全站发不出帖。
	verdict := moderateOrPublish(s.moderator, in.Title, in.Body)
	// 规则标签 need_review：该类型发帖后**必定待审**（人工审核前不进公开列表与 feed）。
	// 与机器审核独立：审核器未命中、甚至审核器为 nil 时也照样待审。
	if s.needsReview(ctx, board) {
		verdict.Status = StatusPending
		if verdict.Reason == "" {
			verdict.Reason = ruleReviewReason
		}
	}

	p := &Post{
		Board: board, Title: in.Title, Body: in.Body,
		Attachments: append([]string(nil), in.Attachments...), AuthorID: authorID,
		Anonymous:        in.Anonymous || s.isAnonymousUser(ctx, authorID),
		Status:           verdict.Status,
		ModerationReason: verdict.Reason,
		Detail:           detail,
		PublishedAt:      now, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.Create(ctx, p); err != nil {
		return nil, err
	}
	s.invalidateBoard(board)

	// 只有已发布的帖才进信息流。
	//
	// 待审帖进流会让它在 /feed 里露出来，等于审核形同虚设。
	// 管理员放行后由管理端操作补进流（见 Approve）。
	if p.Status != StatusPublished {
		s.auditModeration(ctx, p)
		return p, nil
	}

	// 同步进内容流（旁路：失败不影响发帖结果）。
	s.fireFeed(func(h FeedHook) {
		h.PostCreated(ctx, FeedEvent{
			ID:       p.ID,
			AuthorID: p.AuthorID,
			Title:    p.Title,
			Body:     p.Body,
			// 匿名标记要带进信息流：否则帖子在 /posts 里是匿名的，
			// 到了 /feed 又把作者名显示出来——同一个内容两处口径不一致。
			Anonymous: p.Anonymous,
			// 不传姓名：展示名由装配层按 AuthorID 解析成 nickname，
			// 且绝不用真实姓名（见 post.FeedEvent 的注释）。
			PublishedAt: p.PublishedAt,
		})
	})
	return p, nil
}

// Update 编辑一条帖子：仅作者、且必须在 publishedAt 起 24h 窗口内。
func (s *Service) Update(ctx context.Context, actorID, id int64, in UpdateInput) (*Post, error) {
	if actorID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Deleted() {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	// 非作者返回 not_found 而非 forbidden，避免用状态码探测「这条帖子存在」。
	if p.AuthorID != actorID {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	now := s.clock.Now()
	if !WithinEditWindow(p.PublishedAt, now) {
		return nil, apperr.Errorf(apperr.CodeLocked, "超过 %d 小时编辑窗口", int(EditWindow.Hours()))
	}

	// 记录改前的标题/正文，用于判断是否真的改了内容（见下方审核）。
	oldTitle, oldBody, oldStatus := p.Title, p.Body, p.Status

	if in.Title != nil {
		if err := ValidateText("标题", *in.Title, MaxTitleLen); err != nil {
			return nil, err
		}
		p.Title = *in.Title
	}
	if in.Body != nil {
		if err := ValidateText("正文", *in.Body, MaxBodyLen); err != nil {
			return nil, err
		}
		p.Body = *in.Body
	}
	if in.Attachments != nil {
		if err := ValidateAttachments(*in.Attachments); err != nil {
			return nil, err
		}
		// 同 Create：编辑时替换附件也必须只引用本人上传的 key。
		if err := s.ownership.ValidateOwned(*in.Attachments, actorID); err != nil {
			return nil, err
		}
		p.Attachments = append([]string(nil), (*in.Attachments)...)
	}
	// Detail 只有非 nil 才改：nil 表示「这次不动结构化字段」。
	// 注意 board 不可编辑，所以规则仍按 p.Board 取（与创建时同一套）。
	if in.Detail != nil {
		detail, err := s.validateDetailFor(ctx, p.Board, in.Detail)
		if err != nil {
			return nil, err
		}
		p.Detail = detail
	}

	// **内容真的变了就重跑机器审核**。
	//
	// 不重跑的话审核形同虚设：先发一句干净话拿到 published，
	// 24h 编辑窗口内改成任意违规内容，全程没有机器/人工复核，
	// 而且改动直接对全站可见。
	//
	// 反过来也要处理：待审帖被作者改成干净内容后，应当自动或至少
	// 保持待审（不能因为「改了一次」就自己放行）——所以这里只做
	// 「命中则降级」，**不做自动放行**。放行仍然只能由管理员 Moderate。
	//
	// 只改附件/Detail 不重跑：那些不参与审核（见 moderation.go 的说明）。
	contentChanged := p.Title != oldTitle || p.Body != oldBody
	if contentChanged {
		verdict := moderateOrPublish(s.moderator, p.Title, p.Body)
		if verdict.Status != StatusPublished {
			// 命中：无论是已发布还是待审，都降为待审。
			p.Status = StatusPending
			p.ModerationReason = verdict.Reason
		}
		// 未命中时**不**改写 status：
		//   - 原本已发布 → 保持已发布；
		//   - 原本待审   → 保持待审（可能因别的词命中过，等人工看）。
		// 这样避免「改个错别字就把待审帖自动放行」。
		//
		// 规则标签 need_review 例外：带标签的类型只要改了标题/正文，就必须
		// 重新待审——管理员放行后再改内容不能绕过审核直接公开。
		if s.needsReview(ctx, p.Board) {
			p.Status = StatusPending
			if verdict.Status == StatusPublished {
				p.ModerationReason = ruleReviewReason
			}
		}
	}

	t := now
	p.EditedAt = &t
	p.UpdatedAt = now
	if err := s.repo.Update(ctx, p); err != nil {
		return nil, err
	}
	// 状态变了必须显式落库：Update 只覆盖标题/正文/附件等可写字段，
	// 不写 status（那样会让「编辑」意外重置审核状态），也**不写
	// moderation_reason**——所以这里把命中原因一起传下去。
	if p.Status != oldStatus {
		if err := s.repo.SetStatus(ctx, id, p.Status, p.ModerationReason); err != nil {
			return nil, err
		}
	}

	s.invalidateBoard(p.Board)
	s.invalidateDetail(ctx, id)

	// 从「已发布」变成「待审」：必须从信息流下架，否则 /feed 还留着
	// 那条已经不该公开的内容。
	wasPublished := oldStatus == StatusPublished || oldStatus == ""
	if wasPublished && p.Status != StatusPublished {
		s.fireFeed(func(h FeedHook) {
			h.PostDeleted(ctx, id)
		})
		s.auditModeration(ctx, p)
	}
	return p, nil
}

// Moderate 是管理端的审核操作：放行或拒绝一条待审帖。
//
// approve=true  → status=published，并**补进信息流**
// approve=false → status=rejected，仅管理端可见
//
// reason 是给作者看的驳回/审核说明（2026-12-15 新增）。
// 只有 approve=false 时才写入——放行不需要解释，而且若在放行时写入，
// 会把当初被拦的原因覆盖掉（那是事后追溯的依据）。
//
// ## 为什么放行要补进信息流
//
// 待审帖在 Create 时因为不是 published 而跳过了进流（否则审核形同虚设）。
// 放行后若不补，帖子会出现在 /posts 却永远不在 /feed——用户会在两个页面
// 看到不一致的内容，且很难解释。
//
// ## 为什么拒绝不删帖
//
// 机器误判是必然的。拒绝只是「不给公开看」，作者仍能在「我的帖子」
// 看到自己写了什么，也留了申诉依据。真要删由 Delete 负责。
//
// ## 幂等性
//
// 重复放行同一条是幂等的（状态已经是 published 就直接返回成功）：
// 管理员连点两次不该报错。靠「状态是否真的变了」来避免重复进流。
func (s *Service) Moderate(ctx context.Context, id int64, approve bool, reason string) (*Post, error) {
	if id <= 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Deleted() {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子已删除，无法审核")
	}

	target := StatusPublished
	// 只有驳回才带原因：放行时把 reason 置空，避免覆盖历史命中原因。
	writeReason := ""
	if !approve {
		target = StatusRejected
		writeReason = strings.TrimSpace(reason)
	}

	// 状态没变：幂等返回，且不重复进流。
	//
	// 例外：状态没变但**这次给了新原因**——管理员可能就是想补一句说明，
	// 或者改一个字。此时仍要写原因，否则「改驳回理由」这个操作永远无效。
	if p.Status == target {
		if writeReason != "" && writeReason != p.ModerationReason {
			if err := s.repo.SetStatus(ctx, id, target, writeReason); err != nil {
				return nil, err
			}
			p.ModerationReason = writeReason
		}
		return p, nil
	}

	// 空状态按 published 处理（历史数据没写状态）。
	wasPublished := p.Status == StatusPublished || p.Status == ""

	if err := s.repo.SetStatus(ctx, id, target, writeReason); err != nil {
		return nil, err
	}
	p.Status = target
	if writeReason != "" {
		p.ModerationReason = writeReason
	}

	// 板级列表缓存要失效，否则管理员放行后公开列表仍是旧的。
	s.invalidateBoard(p.Board)

	switch {
	case target == StatusPublished && !wasPublished:
		// 待审 → 放行：补进信息流。
		s.fireFeed(func(h FeedHook) {
			h.PostCreated(ctx, FeedEvent{
				ID:          p.ID,
				AuthorID:    p.AuthorID,
				Title:       p.Title,
				Body:        p.Body,
				Anonymous:   p.Anonymous,
				PublishedAt: p.PublishedAt,
			})
		})
	case target != StatusPublished && wasPublished:
		// 已发布 → 拒绝/撤回：从信息流下架。
		s.fireFeed(func(h FeedHook) {
			h.PostDeleted(ctx, p.ID)
		})
	}

	return p, nil
}

// Delete 软删一条帖子（仅作者）并异步清理附件对象。
func (s *Service) Delete(ctx context.Context, actorID, id int64) error {
	if actorID <= 0 {
		return apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if p.Deleted() {
		return nil // 幂等
	}
	if p.AuthorID != actorID {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if err := s.repo.MarkDeleted(ctx, id, s.clock.Now()); err != nil {
		return err
	}
	s.afterPostDeleted(ctx, id, p)
	// 只清理「属主 == 帖子作者」的 key：作者删自己的帖子时 actorID==p.AuthorID。
	s.cleanupAttachments(p.Attachments, p.AuthorID)
	return nil
}

// AdminUpdate 是管理端编辑（不校验作者与编辑窗口）。
//
// 与用户端 Update 刻意分开而不是给它加「管理员跳过」的布尔参数：
// 那种开关一旦在某处漏传 true，用户就能绕过编辑窗口——这是最难发现的越权形态。
// 独立方法让「谁在用不受限更新」在代码里一眼可见。
//
// 只有非 nil 的字段会被改（PATCH 语义），避免管理端保存表单时把没带的字段清空。
func (s *Service) AdminUpdate(ctx context.Context, id int64, in UpdateInput) (*Post, error) {
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Deleted() {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if in.Title != nil {
		if err := ValidateText("标题", *in.Title, MaxTitleLen); err != nil {
			return nil, err
		}
		p.Title = *in.Title
	}
	if in.Body != nil {
		if err := ValidateText("正文", *in.Body, MaxBodyLen); err != nil {
			return nil, err
		}
		p.Body = *in.Body
	}
	if in.Attachments != nil {
		if err := ValidateAttachments(*in.Attachments); err != nil {
			return nil, err
		}
		p.Attachments = *in.Attachments
	}
	if in.Detail != nil {
		p.Detail = in.Detail
	}
	if err := s.repo.Update(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// AdminDelete 是管理端软删（不校验作者；记审计由装配层负责）。
func (s *Service) AdminDelete(ctx context.Context, id int64) error {
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if p.Deleted() {
		return nil
	}
	if err := s.repo.MarkDeleted(ctx, id, s.clock.Now()); err != nil {
		return err
	}
	s.afterPostDeleted(ctx, id, p)
	// 管理端删除没有「本人」语义；用帖子作者的身份做归属判定，只删该帖真正属主
	// 上传的 key（fail-closed：查不到归属的 key 一律跳过）。
	s.cleanupAttachments(p.Attachments, p.AuthorID)
	return nil
}

// afterPostDeleted 是普通删除与管理端删除共用的后续动作。
//
// 级联软删该帖下的全部留言：帖子都没了，留言单独留着没有意义
// （列表/详情入口已随帖子消失，只会在管理端变成孤儿数据）。
// 用一条 UPDATE 完成（MarkRepliesDeletedByPost），不是逐条删——
// 逐条删是 N+1 且中间失败会留下半状态。
func (s *Service) afterPostDeleted(ctx context.Context, id int64, p *Post) {
	if err := s.repo.MarkRepliesDeletedByPost(ctx, id, s.clock.Now()); err != nil {
		// 级联失败不回滚帖子删除（已经 MarkDeleted 了，回滚要引入事务，
		// 而本域 Repo 接口是有意不带事务的）。孤儿评论不会对外可见：
		// 读路径都先检查帖子状态，帖子已删就不再下发其留言。
		if s.logger != nil {
			s.logger.Warn("级联软删评论失败", "err", err, "postID", id)
		}
	}
	s.invalidateBoard(p.Board)
	s.invalidateDetail(ctx, id)
	// 把流里的对应条目下架（旁路：失败不影响删除结果）。
	s.fireFeed(func(h FeedHook) { h.PostDeleted(ctx, id) })
}

// cleanupAttachments 异步清理附件对象。
//
// 旁路语义（Spec：「失败只记日志 + 计数，不阻塞软删」）：用独立 goroutine
// 与独立 context（请求 ctx 在响应后会被 cancel），逐个 Delete；失败只累加
// 计数并记 Warn，绝不回滚或影响已成功的软删。
//
// ownerID 是「本次删除所依据的属主身份」（读者侧删帖=当前作者，管理端删帖=帖子作者）。
// **归属判定（安全）**：只删 s.ownership.OwnedBy(k, ownerID) 为真的 key。
// 未登记归属、属主不符的 key 一律跳过（fail-closed），从而堵住「把别人的对象 key
// 塞进自己帖子、再删自己帖子清掉他人附件」的越权破坏。
func (s *Service) cleanupAttachments(keys []string, ownerID int64) {
	if s.store == nil || len(keys) == 0 {
		return
	}
	store, logger := s.store, s.logger
	// 在启动 goroutine **之前**就把要删的 key 过滤好：归属是确定的，不需要在
	// 异步里重算；也避免在 goroutine 里持有 ownership 锁做逐条过滤。
	owned := make([]string, 0, len(keys))
	for _, k := range keys {
		if s.ownership.OwnedBy(k, ownerID) {
			owned = append(owned, k)
		} else if logger != nil {
			// 只记标识性字段（key），不记归属内容；旁路日志不影响主业务。
			logger.Warn("附件对象清理跳过：归属不明或属主不符（fail-closed）", "key", k)
		}
	}
	if len(owned) == 0 {
		return
	}
	go func() {
		// **必须带超时**：用 Background 且不设期限的话，对象存储挂住时
		// 这个 goroutine 会无限期阻塞；反复删帖就会不断泄漏 goroutine，
		// 最终把进程拖死。旁路任务更应该自我约束，而不是指望下游会返回。
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		for _, k := range owned {
			if err := store.Delete(ctx, k); err != nil {
				s.cleanupFailures.Add(1)
				if logger != nil {
					logger.Warn("附件对象清理失败（旁路，不影响主业务）", "key", k, "err", err)
				}
			}
		}
	}()
}

// AddReply 发一条留言。parentReplyID 为 0 表示直接评论帖子（一级评论），
// 非 0 表示回复同帖的另一条留言（多级评论）。
func (s *Service) AddReply(ctx context.Context, actorID, postID, parentReplyID int64, body string) (*Reply, error) {
	if actorID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	if err := ValidateText("留言", body, MaxReplyBodyLen); err != nil {
		return nil, err
	}
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	if p.Deleted() {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	// 父评论校验：存在、未软删、且属于同一帖子。
	// 拒绝跨帖引用——否则 A 帖的评论区能挂 B 帖的评论 id，
	// 而详情按 post_id 查列表时这条评论永远显示不出来，成为不可见的幽灵数据。
	if parentReplyID < 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "父评论 id 非法")
	}
	var targetUserID int64
	if parentReplyID > 0 {
		parent, err := s.repo.FindReplyByID(ctx, parentReplyID)
		if err != nil || parent.Deleted() || parent.PostID != postID {
			return nil, apperr.Errorf(apperr.CodeNotFound, "父评论不存在")
		}
		// 记录被回复者：多级评论时是父评论作者，落库供「谁回复了我」查询。
		// 一级评论留 0——帖主收到的是 reply 通知，不需要在这里重复记。
		targetUserID = parent.AuthorID
	}
	r := &Reply{
		PostID: postID, ParentReplyID: parentReplyID, TargetUserID: targetUserID,
		Body: body, AuthorID: actorID, PublishedAt: s.clock.Now(),
	}
	if err := s.repo.CreateReply(ctx, r); err != nil {
		return nil, err
	}
	// 留言改变了详情里的回复列表、replyCount 与热度排序。
	s.invalidateDetail(ctx, postID)
	s.invalidateBoard(p.Board)
	s.syncFeedMetrics(ctx, postID)

	// 通知派生（旁路）：一级评论 → 收件人是帖主；回复评论 → 收件人是父评论作者。
	// 必须在业务写入成功**之后**触发；钩子内部非阻塞，失败不影响本次返回。
	if parentReplyID > 0 {
		s.fire(ctx, Actor{Action: "reply:comment", ActorID: actorID, PostID: postID, ReplyID: parentReplyID})
	} else {
		s.fire(ctx, Actor{Action: "reply", ActorID: actorID, PostID: postID, ReplyID: r.ID})
	}
	return r, nil
}

// React 建立或取消一条点赞/收藏。
//
// targetType/kind 用 string 接 HTTP 传入的枚举值，靶子 id 单独用 int64。
// 重复建立/重复取消都是幂等（repo 返回 created/removed=false，不报错）。
//
// 兼容说明：此签名被装配层的通知派生测试（internal/app/notify_wiring_test.go）
// 直接调用，故保持不变、不追加 postID 参数。postID 传 0 表示「非嵌套资源调用，
// 不做父子归属校验」。HTTP 的嵌套资源路由（/posts/:id/replies/:replyId/like）
// 必须改走 ReactOnComment，由它把 :id 传进来做归属校验。
func (s *Service) React(ctx context.Context, actorID int64, targetType string, targetID int64, kind string, add bool) error {
	return s.react(ctx, actorID, targetType, targetID, kind, add, 0, false)
}

// ReactWithOptions 与 React 语义一致，额外支持匿名点赞/收藏（仅 add=true 时生效）。
func (s *Service) ReactWithOptions(ctx context.Context, actorID int64, targetType string, targetID int64, kind string, add, anonymous bool) error {
	return s.react(ctx, actorID, targetType, targetID, kind, add, 0, anonymous)
}

// ReactOnComment 供嵌套资源路由 POST/DELETE /posts/:id/replies/:replyId/like 调用。
//
// 安全修复：旧实现里 reactCommentHandler 完全忽略 URL 里的 :id，只用全局 replyId
// 查靶子，于是「POST /posts/任意数字/replies/<他人replyId>/like」都能越过父资源
// 边界对全站任意留言点赞（并派生通知）。这里把 postID 一起带进来，在建立反应前
// 校验「该留言确实属于 URL 里的这条帖子」，不匹配返回 not_found（与不存在同码，
// 不泄露资源存在性）。
func (s *Service) ReactOnComment(ctx context.Context, actorID, postID, replyID int64, kind string, add bool) error {
	if postID <= 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	return s.react(ctx, actorID, string(TargetComment), replyID, kind, add, postID, false)
}

// react 是 React / ReactOnComment 的共用实现。
//
// postID > 0 且靶子是 comment 时，ensureTarget 会校验 r.PostID == postID。
// postID==0（React 的直接调用/内部触发）沿用旧行为，不做父子归属校验。
func (s *Service) react(ctx context.Context, actorID int64, targetType string, targetID int64, kind string, add bool, postID int64, anonymous bool) error {
	if actorID <= 0 {
		return apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	tt, ok := ParseTargetType(targetType)
	if !ok {
		return apperr.Errorf(apperr.CodeValidationFailed, "靶子类型非法")
	}
	rt, ok := ParseReactionKind(kind)
	if !ok {
		return apperr.Errorf(apperr.CodeValidationFailed, "反应类型非法")
	}
	if targetID <= 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "靶子 id 非法")
	}
	// 靶子必须存在且未软删，否则会留下指向空对象的反应。
	// 嵌套资源调用时还要校验留言归属（见 ensureTarget 的 postID 分支）。
	if err := s.ensureTarget(ctx, tt, targetID, postID); err != nil {
		return err
	}
	if add {
		created, err := s.repo.AddReaction(ctx, &Reaction{
			TargetType: tt, TargetID: targetID, Kind: rt, UserID: actorID,
			Anonymous: anonymous || s.isAnonymousUser(ctx, actorID),
		})
		if err != nil {
			return err
		}
		if created && tt == TargetPost {
			s.invalidateDetail(ctx, targetID)
			s.afterPostMetricsChanged(ctx, targetID)
		}
		// 只在「首次真正建立」时触发通知：重复点赞（幂等 no-op）不该再打扰帖主。
		// 收藏不产生通知（决策-通知派生规则.md Q1 的既有 5 个触发点不含收藏；
		// 2026-12-30 新增的举报通知同样不涉及收藏）。
		if created && rt == ReactionLike {
			ev := Actor{ActorID: actorID}
			switch tt {
			case TargetPost:
				ev.Action = "like:post"
				ev.PostID = targetID
			case TargetComment:
				ev.Action = "like:comment"
				ev.ReplyID = targetID
			}
			s.fire(ctx, ev)
		}
		return nil
	}
	removed, err := s.repo.RemoveReaction(ctx, tt, targetID, rt, actorID)
	if err != nil {
		return err
	}
	if removed && tt == TargetPost {
		s.invalidateDetail(ctx, targetID)
		s.afterPostMetricsChanged(ctx, targetID)
	}
	return nil
}

// afterPostMetricsChanged 在帖子互动计数实际变化后失效板块缓存并通知 FeedMetricsHook。
func (s *Service) afterPostMetricsChanged(ctx context.Context, postID int64) {
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil || p.Deleted() {
		return
	}
	s.invalidateBoard(p.Board)
	s.fireFeedMetrics(ctx, postID, p.Metrics())
}

// syncFeedMetrics 读取帖子最新互动计数并旁路通知装配层同步给信息流。
func (s *Service) syncFeedMetrics(ctx context.Context, postID int64) {
	if s.feedMetricsHook == nil {
		return
	}
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil || p.Deleted() {
		return
	}
	s.fireFeedMetrics(ctx, postID, p.Metrics())
}

// RecordClick 记录一次帖子点击（含防刷去重）；返回本次是否实际计入点击量。
func (s *Service) RecordClick(ctx context.Context, postID, userID int64) (bool, error) {
	if postID <= 0 {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil {
		return false, err
	}
	if p.Deleted() {
		return false, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if s.clickDedup != nil && userID > 0 {
		key := fmt.Sprintf("post:click:%d:%d", postID, userID)
		if !s.clickDedup.AllowClick(ctx, key, clickDedupTTL) {
			return false, nil
		}
	}
	updated, err := s.repo.IncrementClick(ctx, postID, s.clock.Now())
	if err != nil {
		return false, err
	}
	s.invalidateDetail(ctx, postID)
	s.invalidateBoard(updated.Board)
	s.fireFeedMetrics(ctx, postID, updated.Metrics())
	return true, nil
}

// RecomputeHotScores 重算最近 window 内未删帖的热度分，返回更新行数。
func (s *Service) RecomputeHotScores(ctx context.Context, window time.Duration) (int64, error) {
	n, err := s.repo.RecomputeHotScores(ctx, s.clock.Now(), window)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.invalidateAllBoards()
	}
	return n, nil
}

// ensureTarget 确认靶子存在且未软删。
//
// postID > 0 时（嵌套资源调用）对 comment 追加归属校验：留言必须属于该帖子，
// 否则返回 not_found。这是「留言点赞忽略 :id」越权漏洞的修复判定点。
func (s *Service) ensureTarget(ctx context.Context, tt TargetType, id, postID int64) error {
	switch tt {
	case TargetPost:
		p, err := s.repo.FindByID(ctx, id)
		if err != nil {
			return err
		}
		if p.Deleted() {
			return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
		}
		return nil
	case TargetComment:
		r, err := s.repo.FindReplyByID(ctx, id)
		if err != nil {
			return err
		}
		if r.Deleted() {
			return apperr.Errorf(apperr.CodeNotFound, "留言不存在")
		}
		// 嵌套资源：留言必须属于 URL 里的父帖子。用 not_found 与「不存在」同码，
		// 不泄露「这条留言存在但不属于这个帖子」这类存在性差异。
		if postID > 0 && r.PostID != postID {
			return apperr.Errorf(apperr.CodeNotFound, "留言不存在")
		}
		return nil
	default:
		return apperr.Errorf(apperr.CodeValidationFailed, "靶子类型非法")
	}
}

// ReactionStateOf 取某用户对某靶子的反应状态（逐请求现算，不缓存）。
// viewerID 为 0 表示匿名，两个布尔均为 false。
func (s *Service) ReactionStateOf(ctx context.Context, tt TargetType, id, viewerID int64) ReactionState {
	if viewerID <= 0 {
		return ReactionState{}
	}
	st := ReactionState{}
	if ok, err := s.repo.HasReaction(ctx, tt, id, ReactionLike, viewerID); err == nil {
		st.LikedByMe = ok
	}
	if ok, err := s.repo.HasReaction(ctx, tt, id, ReactionFavorite, viewerID); err == nil {
		st.FavoritedByMe = ok
	}
	return st
}

// ReactionCounts 返回某靶子的点赞/收藏数（逐请求现算，不缓存）。
func (s *Service) ReactionCounts(ctx context.Context, tt TargetType, id int64) (likes, favorites int) {
	likes, favorites, _ = s.repo.ReactionCounts(ctx, tt, id)
	return
}

// ---------- 读操作（带短 TTL 缓存） ----------

// cachedList 是列表缓存里存的东西：只存领域行，不存 isMine 等 per-user 字段。
type cachedList struct {
	Items []*Post `json:"items"`
}

// cachedDetail 是详情缓存里存的东西：只存 Post + Replies，不存预签名 URL
// （URL 有短 TTL，必须逐请求现签，避免缓存把过期 URL 继续发出去）。
type cachedDetail struct {
	Post    *Post    `json:"post"`
	Replies []*Reply `json:"replies"`
}

// List 返回某板块（board 为空表示不过滤）的帖子列表，publishedAt 倒序 + 游标。
// List 返回帖子列表。
//
// authorID > 0 时只返回该作者自己的帖子（「我的帖子」）；0 表示公开列表。
// 两种形态共用同一套缓存，靠 authorID 进缓存键来隔离，见 listCacheKey。
func (s *Service) List(ctx context.Context, board Board, authorID int64, after PageCursor, limit int) (ListResult, error) {
	limit = normalizeLimit(limit)

	// mine 请求必须有明确作者；调用方（handler）已挡住未登录，这里再 fail-closed 一次：
	// 若 authorID 被传成 0 却走了 mine 分支，会退化成公开列表——那是隐私事故。
	byAuthor := authorID > 0

	fetch := func(ctx context.Context) ([]*Post, error) {
		if byAuthor {
			return s.repo.ListByAuthor(ctx, authorID, board, after, limit)
		}
		return s.repo.List(ctx, board, after, limit)
	}

	if s.cache != nil {
		key := listCacheKey(board, authorID, s.boardEpoch(board), after, limit)
		if raw, ok := s.cache.Get(ctx, key); ok {
			var cl cachedList
			if err := json.Unmarshal(raw, &cl); err == nil {
				return assembleList(cl.Items, limit), nil
			}
			// 缓存值损坏：当作未命中，继续回源（不把 5xx 抛给客户端）。
		} else {
			rows, err := fetch(ctx)
			if err != nil {
				return ListResult{}, err
			}
			if b, err := json.Marshal(cachedList{Items: rows}); err == nil {
				_ = s.cache.Set(ctx, key, b, DefaultCacheTTL)
			}
			return assembleList(rows, limit), nil
		}
	}

	rows, err := fetch(ctx)
	if err != nil {
		return ListResult{}, err
	}
	return assembleList(rows, limit), nil
}

// AuthorPublicStats 返回某作者公开帖的互动总量（供用户主页展示）。
//
// 只统计 published 且非匿名帖（见 repo.AuthorPublicStats 的说明：
// 匿名帖若计入，看统计数字就能反推出「他匿名发了东西」）。
func (s *Service) AuthorPublicStats(ctx context.Context, authorID int64) (AuthorStats, error) {
	if authorID <= 0 {
		return AuthorStats{}, nil
	}
	return s.repo.AuthorPublicStats(ctx, authorID)
}

// ListPublicByAuthor 返回某用户的**公开**帖子（别人看他的主页用）。
//
// 只含 published 且非匿名——见 repo.ListPublicByAuthor 的说明。
// 不走缓存：
//   - 与「我的帖子」缓存键不同（同一个 authorID，条件差一个 anonymous），
//     共用键会串数据；
//   - 访问量远低于公开列表，加缓存的收益不够抵一次串数据的风险。
func (s *Service) ListPublicByAuthor(ctx context.Context, authorID int64, board Board, after PageCursor, limit int) (ListResult, error) {
	if authorID <= 0 || s.isAnonymousUser(ctx, authorID) {
		return ListResult{Items: []*Post{}}, nil
	}
	limit = normalizeLimit(limit)
	rows, err := s.repo.ListPublicByAuthor(ctx, authorID, board, after, limit)
	if err != nil {
		return ListResult{}, err
	}
	return assembleList(rows, limit), nil
}

// assembleList 从「已按序、已截断到 limit」的行组装列表结果与下一个游标。
func assembleList(rows []*Post, limit int) ListResult {
	var next *PageCursor
	if len(rows) == limit && len(rows) > 0 {
		last := rows[len(rows)-1]
		c := PageCursor{PublishedAt: last.PublishedAt, ID: last.ID}
		next = &c
	}
	return ListResult{Items: rows, Next: next}
}

// ListHot 返回某板块（board 为空表示不过滤）按热度分倒序的帖子列表。
func (s *Service) ListHot(ctx context.Context, board Board, after HotCursor, limit int) (HotListResult, error) {
	limit = normalizeLimit(limit)

	if s.cache != nil {
		key := hotListCacheKey(board, s.boardEpoch(board), after, limit)
		if raw, ok := s.cache.Get(ctx, key); ok {
			var cl cachedList
			if err := json.Unmarshal(raw, &cl); err == nil {
				return assembleHotList(cl.Items, limit), nil
			}
		} else {
			rows, err := s.repo.ListHot(ctx, board, after, limit)
			if err != nil {
				return HotListResult{}, err
			}
			if b, err := json.Marshal(cachedList{Items: rows}); err == nil {
				_ = s.cache.Set(ctx, key, b, DefaultCacheTTL)
			}
			return assembleHotList(rows, limit), nil
		}
	}

	rows, err := s.repo.ListHot(ctx, board, after, limit)
	if err != nil {
		return HotListResult{}, err
	}
	return assembleHotList(rows, limit), nil
}

func assembleHotList(rows []*Post, limit int) HotListResult {
	var next *HotCursor
	if len(rows) == limit && len(rows) > 0 {
		last := rows[len(rows)-1]
		c := HotCursor{HotScore: last.HotScore, PublishedAt: last.PublishedAt, ID: last.ID}
		next = &c
	}
	return HotListResult{Items: rows, Next: next}
}

// Get 返回帖子详情 + 回复 + 附件预签名 URL。软删的视为不存在。
func (s *Service) Get(ctx context.Context, id int64) (*Detail, error) {
	post, replies, err := s.loadDetail(ctx, id)
	if err != nil {
		return nil, err
	}
	if post.Deleted() {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	urls := s.attachmentURLs(post.Attachments)
	return &Detail{Post: post, Replies: replies, AttachmentURLs: urls}, nil
}

// loadDetail 走缓存拿 Post + Replies（不含软删过滤，由调用方判）。
func (s *Service) loadDetail(ctx context.Context, id int64) (*Post, []*Reply, error) {
	if s.cache != nil {
		key := detailCacheKey(id)
		if raw, ok := s.cache.Get(ctx, key); ok {
			var cd cachedDetail
			if err := json.Unmarshal(raw, &cd); err == nil && cd.Post != nil {
				return cd.Post, cd.Replies, nil
			}
		} else {
			post, replies, err := s.fetchDetail(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			if b, err := json.Marshal(cachedDetail{Post: post, Replies: replies}); err == nil {
				_ = s.cache.Set(ctx, key, b, DefaultCacheTTL)
			}
			return post, replies, nil
		}
	}
	return s.fetchDetail(ctx, id)
}

func (s *Service) fetchDetail(ctx context.Context, id int64) (*Post, []*Reply, error) {
	post, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	replies, err := s.repo.ListReplies(ctx, id, MaxPageSize)
	if err != nil {
		return nil, nil, err
	}
	return post, replies, nil
}

// AttachmentURL 返回帖子附件的后端相对路径（客户端自行拼 BASE_URL 并带 Bearer 访问）。
//
// 不再签发 MinIO 预签名直链：帖子附件要按「帖子对当前用户可见，或当前用户是作者」
// 鉴权（GET /posts/attachments/*key），直链绕过校验，且过期前收不回来。
func AttachmentURL(key string) string { return "/posts/attachments/" + key }

// attachmentURLs 把附件 key 列表转成后端相对路径。
// store 为 nil（未配置对象存储）时返回空，与旧 presign 行为一致。
func (s *Service) attachmentURLs(keys []string) []string {
	urls := make([]string, 0, len(keys))
	if s.store == nil {
		return urls
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		urls = append(urls, AttachmentURL(key))
	}
	return urls
}

// OpenAttachment 校验当前用户可读该帖子附件，并打开对象存储流返回 (流, Content-Type)。
//
// 规则：
//   - key 必须是 posts/ 前缀（与 ValidateAttachments 同一口径），否则一律 404——
//     不能借这个端点读任意对象 key；
//   - 找到含该 key 的未软删帖子后：只要有一条「对当前用户可见」（status=published）
//     或「作者就是当前用户」，即可读；否则 404；
//   - 找不到任何未软删帖子（还没发帖，或已删帖）→ 404；
//   - 「没权限」与「不存在」统一 404，不泄露 key 是否存在。
func (s *Service) OpenAttachment(ctx context.Context, viewerID int64, key string) (io.ReadCloser, string, error) {
	if s.store == nil || viewerID <= 0 {
		return nil, "", apperrAttachmentNotFound()
	}
	if len(key) <= len(objectKeyPrefix)+1 || key[:len(objectKeyPrefix)+1] != objectKeyPrefix+"/" {
		return nil, "", apperrAttachmentNotFound()
	}
	rows, err := s.repo.FindByAttachmentKey(ctx, key)
	if err != nil {
		return nil, "", err
	}
	allowed := false
	for _, p := range rows {
		if p.AuthorID == viewerID || statusOrPublished(p.Status) == StatusPublished {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, "", apperrAttachmentNotFound()
	}

	ct := ""
	if info, serr := s.store.Stat(ctx, key); serr == nil {
		ct = info.ContentType
	} else if !errors.Is(serr, platform.ErrObjectNotFound) {
		return nil, "", serr
	}
	rc, err := s.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, platform.ErrObjectNotFound) {
			return nil, "", apperrAttachmentNotFound()
		}
		return nil, "", err
	}
	if ct == "" {
		ct = postContentTypeByExt(key)
	}
	return rc, ct, nil
}

// apperrAttachmentNotFound 是帖子附件鉴权/不存在时的统一 404（不区分「没权限」与「不存在」）。
func apperrAttachmentNotFound() error {
	return apperr.Errorf(apperr.CodeNotFound, "附件不存在")
}

// postContentTypeByExt 按扩展名推断 Content-Type（对象元信息缺失时的兜底）。
// 对应 allowedMedia 白名单（jpg/png/webp/gif/txt），其余一律 octet-stream。
func postContentTypeByExt(key string) string {
	lower := strings.ToLower(key)
	switch {
	case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"):
		return "image/jpeg"
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".txt"):
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// AdminList 返回管理端列表（不过滤板块，含软删信息由 view 决定）。
//
// status 为空表示不过滤（管理员要看全量）；非空时只看该状态，
// 用于「找出所有待审帖」这类工作流。
func (s *Service) AdminList(ctx context.Context, after PageCursor, limit int, status string) (ListResult, error) {
	// 状态取值必须校验：非法值传到底层会让 SQL 静默返回空列表，
	// 管理员会以为「没有待审帖」而不是「参数写错了」。
	// 这种「错得不明显」的失败最难排查。
	if status != "" && !ValidStatus(status) {
		return ListResult{}, apperr.Errorf(apperr.CodeValidationFailed,
			"status 取值非法，仅支持 published / pending / rejected")
	}
	limit = normalizeLimit(limit)
	rows, err := s.repo.ListAll(ctx, after, limit, status)
	if err != nil {
		return ListResult{}, err
	}
	return assembleList(rows, limit), nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultPageSize
	}
	if limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

// FindPost 取一条帖子（含已软删），供装配层的通知派生查收件人用。
//
// 为什么需要一个「不判软删」的读口：通知派生要拿到帖主是谁，
// 而软删的帖子在派生时机上可能刚好被删（并发），此时仍应能算出收件人
// 并让编排层决定是否投递。判读可见性是 handler 的事，不是这里。
//
// 它是**只读、不做权限判定**的窄口：调用方只有装配层。
func (s *Service) FindPost(ctx context.Context, id int64) (*Post, error) {
	if id <= 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	return s.repo.FindByID(ctx, id)
}

// FindReply 取一条留言（含已软删），供通知派生查收件人。
func (s *Service) FindReply(ctx context.Context, id int64) (*Reply, error) {
	if id <= 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "留言 id 非法")
	}
	return s.repo.FindReplyByID(ctx, id)
}

// DeleteReply 删除自己的留言（软删）。
//
// 权限口径与删帖一致：
//   - 只有作者本人能删；非作者一律 404（不泄露「这条留言存在但不是你的」）；
//   - 父帖 id 必须匹配：这是嵌套资源 /posts/:id/replies/:replyId，
//     若只按 replyId 找，调用方可以用 A 帖的 id 删 B 帖下的评论。
//
// 不做「帖主可以删别人在自己帖子下的评论」：那是版主能力，
// 需要单独的权限模型（会涉及通知/申诉），本期不引入。
func (s *Service) DeleteReply(ctx context.Context, actorID, postID, replyID int64) error {
	if actorID <= 0 {
		return apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	if postID <= 0 || replyID <= 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "id 非法")
	}

	// 先确认父帖存在且未删：帖子已删时其下评论由级联路径处理，
	// 不再单独接受写操作（fail-closed）。
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil {
		return err
	}
	if p.Deleted() {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}

	rp, err := s.repo.FindReplyByID(ctx, replyID)
	if err != nil {
		return err
	}
	// 归属校验：评论必须属于该帖，且作者必须是当前用户。
	// 两条都返回 404，避免泄露「评论存在但不属于你/不在这条帖子下」。
	if rp.PostID != postID || rp.AuthorID != actorID {
		return apperr.Errorf(apperr.CodeNotFound, "留言不存在")
	}
	if rp.Deleted() {
		return nil // 幂等
	}
	if err := s.repo.MarkReplyDeleted(ctx, replyID, s.clock.Now()); err != nil {
		return err
	}
	s.invalidateDetail(ctx, postID)
	s.invalidateBoard(p.Board)
	s.syncFeedMetrics(ctx, postID)
	return nil
}
