package feed

// 用户内容偏好（画像）：按来源类型的亲和度。
//
// ## 当前的真实约束（先说清楚，否则算法设计会被误解）
//
// 2026-12-10 核实：track_event 里 0 条带 props，post_replies / post_reactions 都是 0。
// 也就是**没有任何点击与互动历史**。所以：
//
//	click_score  ── 现在恒为 0，采到数据后由任务填充
//	engage_count ── 现在恒为 0
//	major_match  ── 唯一真正有值的信号
//
// 因此本期实现的是**冷启动推荐**：用「学院/专业 ↔ 内容关键词」匹配 +
// 来源类型的静态先验。这不是妥协，是数据现实下的正确起点。
//
// ## 为什么用「按类型的亲和度」而不是逐条打分
//
// 逐条打分要给每条内容算向量、做近邻检索，那是向量库的活（要引 ES/pgvector），
// 超出本项目的依赖边界。按类型的亲和度只需一张窄表，但已经能表达
// 「这个人更看活动还是更看通知」——推荐最重要的一维。

import (
	"context"
	"math"
	"time"
)

// Affinity 是一个用户对某类内容的偏好。
type Affinity struct {
	UserID     int64
	SourceType SourceType

	// ClickScore 是衰减后的点击强度。当前恒为 0。
	ClickScore float64
	// EngageCount 是互动次数（原始计数）。当前恒为 0。
	EngageCount int
	// MajorMatch 是学院/专业与内容匹配的次数。**当前唯一有效的信号**。
	MajorMatch int

	LastClickAt *time.Time
	ComputedAt  time.Time
}

// Score 返回用于排序的偏好分（越大越偏好）。
//
// 权重设计（为什么要这样分配）：
//   - 点击是**最强**信号（用户主动点了），权重 1.0
//   - 互动次之（点赞/评论成本更高但频次低），权重 0.5
//   - 专业匹配是**冷启动兜底**，权重 0.3 —— 它只是"可能相关"，
//     远不如用户真的点过可靠，所以刻意压得低
//
// 除以归一化常数是为了让分落在合理量级，避免某个信号量纲过大
// 把其它信号完全压死。
func (a Affinity) Score() float64 {
	return a.ClickScore*1.0 +
		math.Log1p(float64(a.EngageCount))*0.5 +
		math.Log1p(float64(a.MajorMatch))*0.3
}

// decayFactor 返回时间衰减系数。
//
// 用指数衰减而不是线性：线性衰减到 0 之后就没有了，而指数衰减
// 永远不会真正到 0，更符合「久远兴趣逐渐淡化但不会完全消失」。
//
// 半衰期 14 天：两周前的行为影响力减半。
func decayFactor(age time.Duration) float64 {
	const halfLife = 14 * 24 * time.Hour
	if age <= 0 {
		return 1.0
	}
	return math.Pow(0.5, float64(age)/float64(halfLife))
}

// AffinityRepo 是偏好的持久化接口。
type AffinityRepo interface {
	// Get 取一个用户对某类型的偏好；不存在返回零值（不报错）。
	Get(ctx context.Context, userID int64, st SourceType) (Affinity, error)
	// ListByUser 取一个用户的全部偏好，按 Score 降序。
	//
	// 排序在存储层做（SQL 里有对应索引）：调用方通常只关心
	// 「最偏好的是哪几类」，不必把全表拉回内存再排序。
	ListByUser(ctx context.Context, userID int64) ([]Affinity, error)
	// Upsert 写入/更新一条偏好。
	Upsert(ctx context.Context, a Affinity) error
	// AddClick 记录一次点击（按衰减增量累加）。
	//
	// 单独一个方法而不是让调用方读-改-写：并发点击会丢更新，
	// 而这里可以做成一条 SQL 的原子累加。
	AddClick(ctx context.Context, userID int64, st SourceType, at time.Time, amount float64) error
	// AddEngage 记录一次互动。
	AddEngage(ctx context.Context, userID int64, st SourceType) error
	// AddMajorMatch 记录 n 次学院/专业匹配。
	AddMajorMatch(ctx context.Context, userID int64, st SourceType, n int) error
}

// ProfileProvider 提供用户画像里与推荐相关的部分。
//
// 定义成窄接口而不是直接依赖 identity 域：feed 不该 import 身份域
// （README 架构约束第 1 条），由装配层注入实现。
type ProfileProvider interface {
	// College 与 Major 返回用户的学院与专业；未知返回空串。
	CollegeAndMajor(ctx context.Context, userID int64) (college, major string, err error)
}

// KeywordProvider 提供「专业 → 关键词」的映射。
type KeywordProvider interface {
	KeywordsForMajor(ctx context.Context, major string) ([]MajorKeyword, error)
}

// MajorKeyword 是一个专业关键词及其权重。
type MajorKeyword struct {
	Keyword string
	Weight  float64
}

// Service 上的画像相关方法。见 affinity_service.go。
