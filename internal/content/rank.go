package content

import (
	"math"
	"time"
)

// Metrics 是一条内容用于计算热度的四维互动计数。
// 帖子域与信息流共用同一套口径，避免两处各自调参导致排序割裂。
type Metrics struct {
	Clicks    int
	Likes     int
	Replies   int
	Favorites int
}

// 热度公式常量（与 migrations/0027_content_ranking.sql 里的 SQL 表达式保持逐字一致）。
const (
	RankWeightClick    = 1.0
	RankWeightLike     = 2.0
	RankWeightReply    = 3.0
	RankWeightFavorite = 4.0

	// RankAgeOffsetHours 平滑项：防止刚发布 1 分钟时分母过小导致分数畸高。
	RankAgeOffsetHours = 2.0
	// RankGravity 时间衰减重力指数：经典 1.5 次方衰减。
	RankGravity = 1.5

	// DefaultPostPrior 帖子默认基础先验：保证 0 互动新帖也有起步分，不被老帖永久压死。
	DefaultPostPrior = 1.0
)

// HotScore 按「对数互动分 + 先验 / 时间重力衰减」计算基础热度分。
//
// 公式：
//
//	engagement = ln(1+clicks)*1 + ln(1+likes)*2 + ln(1+replies)*3 + ln(1+favorites)*4
//	hotScore   = (engagement + prior) / (max(ageHours, 0) + 2.0)^1.5
//
// 特性：
//   - 对数压缩防单一维度刷量；
//   - 0 互动时严格按发布时间倒序（新内容永远高于旧内容）；
//   - age <= 0 视作 0（容忍时钟微抖动）。
func HotScore(m Metrics, age time.Duration, prior float64) float64 {
	clicks := maxInt(m.Clicks, 0)
	likes := maxInt(m.Likes, 0)
	replies := maxInt(m.Replies, 0)
	favorites := maxInt(m.Favorites, 0)

	engagement := math.Log1p(float64(clicks))*RankWeightClick +
		math.Log1p(float64(likes))*RankWeightLike +
		math.Log1p(float64(replies))*RankWeightReply +
		math.Log1p(float64(favorites))*RankWeightFavorite

	if prior < 0 {
		prior = 0
	}
	ageHours := age.Hours()
	if ageHours < 0 {
		ageHours = 0
	}
	denom := math.Pow(ageHours+RankAgeOffsetHours, RankGravity)
	return (engagement + prior) / denom
}

func maxInt(v, floor int) int {
	if v < floor {
		return floor
	}
	return v
}
