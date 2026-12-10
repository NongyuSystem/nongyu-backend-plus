package feed

// 回灌刷新：GET /feed 判定数据是否该刷新，该刷就下发配方 + 票据。
//
// ## 整体流程
//
//	GET /feed（无条件第一页）
//	  ↓
//	① 距上次成功回灌 > staleAfter（默认 10 分钟）？
//	② 未被节流（上次下发配方距今 > offerThrottle）？
//	  ↓ 都满足
//	响应里带 refresh: { recipe, ingestToken, ttlSeconds, reason }
//	  ↓
//	客户端按配方抓 i川农 → POST /feed/secondclass/activities（带票据）
//	  ↓
//	更新 last_ingest_at → 下次 /feed 不再下发配方
//
// ## 「无条件」的判定（维护者定）
//
// 只有同时满足以下 5 条才算「无条件第一页」：
//
//	无 cursor、无 source、无 pinned、无 from/to、无 q
//
// **limit 不参与判定**：limit 只影响返回多少条，不影响「这是不是一次
// 拉取全量首屏的请求」。若让 limit 参与，会出现「limit=20 触发回灌、
// limit=50 不触发」这种同一动作行为不一致的荒谬结果。

import (
	"context"
	"errors"
	"time"
)

// 刷新相关的默认参数。
const (
	// staleAfter 是数据被视为「旧」的阈值：上次回灌距今超过它就要刷新。
	//
	// 10 分钟是维护者定的。二课活动列表的更新频率远低于此，
	// 但太长的阈值会让用户看到过期活动（报名已截止却还显示）。
	staleAfter = 10 * time.Minute

	// offerThrottle 是「下发配方」的节流间隔。
	//
	// 与 staleAfter 分开：下发了配方不代表客户端真的去抓了。
	// 如果客户端拿了配方却不回灌，只看 last_ingest_at 会导致每次请求
	// 都下发配方，把二课接口打爆。
	offerThrottle = 2 * time.Minute

	// failBackoff 是连续失败后的退避间隔。
	failBackoff = 15 * time.Minute
)

// IngestState 是回灌状态的快照。
type IngestState struct {
	LastIngestAt *time.Time
	LastOfferAt  *time.Time
	LastFailAt   *time.Time
	LastError    string
	IngestCount  int64
	UpdatedAt    time.Time
}

// IngestStateRepo 是回灌状态的持久化接口。
type IngestStateRepo interface {
	// Get 读当前状态（单行）。
	Get(ctx context.Context) (IngestState, error)
	// MarkIngested 记录一次成功回灌。
	MarkIngested(ctx context.Context, at time.Time) error
	// MarkOffered 记录一次「已下发配方」。
	MarkOffered(ctx context.Context, at time.Time) error
	// MarkFailed 记录一次回灌失败。
	MarkFailed(ctx context.Context, at time.Time, reason string) error
}

// RefreshHint 是随 /feed 响应下发的刷新提示。
type RefreshHint struct {
	// Recipe 是客户端该发的请求配方。
	Recipe any `json:"recipe"`
	// IngestToken 是回灌票据，提交时必须带上。
	IngestToken string `json:"ingestToken,omitempty"`
	// IngestTTLSeconds 是票据剩余有效秒数。
	IngestTTLSeconds int `json:"ingestTTLSeconds,omitempty"`
	// Reason 说明为什么要求刷新（便于客户端展示与排障）。
	Reason string `json:"reason"`
	// StaleSeconds 是数据已陈旧的秒数。
	StaleSeconds int `json:"staleSeconds"`

	// DetailRecipe 是「补单条详情」的配方。
	//
	// 为什么随刷新一起下发：列表接口不含 description / signupEndTime /
	// realPeriod（实测 20/20 全空），用户点开某条时必须再抓一次详情。
	// 随刷新一起给，客户端点开时就不必再要一次配方。
	DetailRecipe any `json:"detailRecipe,omitempty"`
	// DetailIngestToken 是详情回灌的票据（actDetail 类型）。
	DetailIngestToken string `json:"detailIngestToken,omitempty"`
	// DetailIngestTTLSeconds 是详情票据剩余秒数。
	DetailIngestTTLSeconds int `json:"detailIngestTTLSeconds,omitempty"`
}

// RecipeProvider 提供「按 dataType 取配方」的能力。
//
// 定义成窄接口而不是 import secondclass：feed 不该依赖那个包
// （README 架构约束第 1 条），由装配层适配。
type RecipeProvider interface {
	// RecipeFor 返回该 dataType 的配方与票据。
	//
	// 票据由实现方负责下发与登记；feed 只透传。
	RecipeFor(ctx context.Context, dataType, userID string) (recipe any, token string, ttlSeconds int, err error)
}

// IsUnconditionalFirstPage 判断这次查询是否算「无条件第一页」。
//
// 只有这种请求才代表「用户在拉取全量首屏」，才应该触发回灌判定。
//
// 判定条件（维护者定）：无 cursor、无 source、无 pinned、无 from/to、无 q。
//
// **limit 刻意不参与**：它只影响返回条数，不影响请求语义。
func IsUnconditionalFirstPage(q Query, cursorRaw string) bool {
	if cursorRaw != "" {
		return false // 不是第一页
	}
	if q.Source != "" {
		return false // 按来源筛选
	}
	if q.Pinned != nil {
		return false // 按置顶筛选
	}
	if !q.From.IsZero() || !q.To.IsZero() {
		return false // 有时间范围
	}
	if q.Keyword != "" {
		return false // 搜索
	}
	// limit 不判：见函数注释。
	return true
}

// MaybeOfferRefresh 判定是否需要下发刷新配方；需要则返回提示。
//
// 返回 nil 表示不需要刷新（数据还新、或被节流、或未装配相关能力）。
//
// 三个条件全部满足才下发：
//  1. 距上次成功回灌 > staleAfter；
//  2. 距上次下发配方 > offerThrottle（防反复下发）；
//  3. 不在失败退避期内（连续失败时拉长间隔）。
func (s *Service) MaybeOfferRefresh(ctx context.Context, userID string) (*RefreshHint, error) {
	// 未装配任何一项能力时静默返回 nil：刷新是增强功能，
	// 缺能力不该让 /feed 报错。
	if s.ingestState == nil || s.recipes == nil {
		return nil, nil
	}

	st, err := s.ingestState.Get(ctx)
	if err != nil {
		// 读状态失败不阻断 /feed：记日志由调用方处理，这里返回 nil。
		return nil, err
	}

	now := s.now()

	// ① 数据还新？
	if st.LastIngestAt != nil && now.Sub(*st.LastIngestAt) < staleAfter {
		return nil, nil
	}

	// ② 节流：刚下发过配方？
	if st.LastOfferAt != nil && now.Sub(*st.LastOfferAt) < offerThrottle {
		return nil, nil
	}

	// ③ 失败退避中？
	if st.LastFailAt != nil && now.Sub(*st.LastFailAt) < failBackoff {
		return nil, nil
	}

	// 下发配方。票据由 secondclass 侧登记（一次性、防重放）。
	recipe, token, ttl, err := s.recipes.RecipeFor(ctx, IngestDataTypeActList, userID)
	if err != nil {
		return nil, err
	}

	// 记录「已下发」，避免同一客户端连续触发。
	if err := s.ingestState.MarkOffered(ctx, now); err != nil {
		// 记录失败不影响本次下发：最坏情况是下次又多给一次配方。
		_ = err
	}

	// 陈旧秒数：从未回灌过时给一个极大值，便于客户端区分「首次」。
	var staleSeconds int
	if st.LastIngestAt == nil {
		staleSeconds = -1 // -1 表示「从未回灌」
	} else {
		staleSeconds = int(now.Sub(*st.LastIngestAt).Seconds())
	}

	reason := "数据已过期"
	if st.LastIngestAt == nil {
		reason = "尚未回灌过"
	}

	hint := &RefreshHint{
		Recipe:           recipe,
		IngestToken:      token,
		IngestTTLSeconds: ttl,
		Reason:           reason,
		StaleSeconds:     staleSeconds,
	}

	// 顺带下发详情配方与票据。
	//
	// 详情票据失败**不影响**主刷新：列表能刷就是主要收益，
	// 详情补全是增强。签不出详情票时只留空，客户端点开时会拿不到
	// detailIngestToken，此时它可以选择不补（数据仍可用）。
	if dRecipe, dToken, dTTL, derr := s.recipes.RecipeFor(
		ctx, IngestDataTypeActDetail, userID); derr == nil {
		hint.DetailRecipe = dRecipe
		hint.DetailIngestToken = dToken
		hint.DetailIngestTTLSeconds = dTTL
	}

	return hint, nil
}

// RecordIngestSuccess 记录一次成功回灌（供回灌端点调用）。
func (s *Service) RecordIngestSuccess(ctx context.Context) error {
	if s.ingestState == nil {
		return nil
	}
	return s.ingestState.MarkIngested(ctx, s.now())
}

// RecordIngestFailure 记录一次回灌失败。
func (s *Service) RecordIngestFailure(ctx context.Context, reason string) error {
	if s.ingestState == nil {
		return nil
	}
	return s.ingestState.MarkFailed(ctx, s.now(), reason)
}

// ErrNoIngestState 表示未装配回灌状态存储。
var ErrNoIngestState = errors.New("feed: 未装配回灌状态存储")

// WithIngestState 注入回灌状态存储。
func (s *Service) WithIngestState(r IngestStateRepo) *Service {
	s.ingestState = r
	return s
}

// WithRecipes 注入配方提供者。
func (s *Service) WithRecipes(r RecipeProvider) *Service {
	s.recipes = r
	return s
}

// HasRefresh 报告刷新能力是否已装配。
func (s *Service) HasRefresh() bool {
	return s.ingestState != nil && s.recipes != nil
}
