package feed

import (
	"encoding/base64"
	"math"
	"strconv"
	"strings"
	"time"

	"nongyu-backend-plus/internal/content"
)

// SourcePrior 返回各内容来源的基础先验分。
//
// 与 migrations/0027_content_ranking.sql 里的 CASE 表达式逐字一致：
//   - activity / secondclass_post: 1.2（有时效、需行动）
//   - announcement: 1.0（学校通知）
//   - post: 0.9（用户帖子）
//   - ad: 0.2（广告，刻意压低）
//   - 其它未知来源兜底 1.0
func SourcePrior(st SourceType) float64 {
	switch st {
	case SourceActivity:
		return 1.2
	case SourceSecondclassPost:
		return 1.2
	case SourceAnnouncement:
		return 1.0
	case SourcePost:
		return 0.9
	case SourceAd:
		return 0.2
	default:
		return 1.0
	}
}

// SortMode 是内容流的排序模式。
type SortMode string

const (
	// SortRecommend 推荐排序（默认）：首页 Top 60 轻量偏好加权 + 同源打散，翻页退回热度序。
	SortRecommend SortMode = "recommend"
	// SortHot 热度排序：保持置顶/活跃分层，LayerNormal 内按 hot_score 降序。
	SortHot SortMode = "hot"
	// SortLatest 时间排序：保持置顶/活跃分层，各层内按 feed_at 降序。
	SortLatest SortMode = "latest"
)

// ParseSortMode 解析排序模式；空串默认返回 SortRecommend。
func ParseSortMode(s string) (SortMode, bool) {
	switch strings.TrimSpace(s) {
	case "", string(SortRecommend):
		return SortRecommend, true
	case string(SortHot):
		return SortHot, true
	case string(SortLatest):
		return SortLatest, true
	default:
		return "", false
	}
}

// HotCursor 是热度排序分页游标。
//
// 对应排序键：(layer ASC, sort_score DESC, feed_at DESC, id DESC)，
// 其中 sort_score 在 LayerNormal(2) 内为 HotScore，其余层恒为 0。
type HotCursor struct {
	Layer    int
	HotScore float64
	FeedAt   time.Time
	ID       int64
}

// Zero 判断是否为零值（第一页）。
func (c HotCursor) Zero() bool { return c.ID == 0 && c.FeedAt.IsZero() }

// EncodeHotCursor 把热度游标编成不透明串。
//
// 编码格式：base64url("h|<layer>|<Float64bits(HotScore)>|<FeedAt.UnixNano()>|<ID>")。
// 用 Float64bits 保真 IEEE-754 位模式，避免浮点格式化截断导致翻页边界漂移。
func EncodeHotCursor(c HotCursor) string {
	raw := "h|" +
		strconv.Itoa(c.Layer) + "|" +
		strconv.FormatUint(math.Float64bits(c.HotScore), 10) + "|" +
		strconv.FormatInt(c.FeedAt.UnixNano(), 10) + "|" +
		strconv.FormatInt(c.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeHotCursor 解析热度游标；空串返回零值（第一页）。
func DecodeHotCursor(raw string) (HotCursor, bool) {
	if strings.TrimSpace(raw) == "" {
		return HotCursor{}, true
	}
	dec, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return HotCursor{}, false
	}
	parts := strings.Split(string(dec), "|")
	if len(parts) != 5 || parts[0] != "h" {
		return HotCursor{}, false
	}
	layer, err := strconv.Atoi(parts[1])
	if err != nil || layer < 0 || int(Layer(layer)) > int(LayerCold) {
		return HotCursor{}, false
	}
	bits, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return HotCursor{}, false
	}
	score := math.Float64frombits(bits)
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return HotCursor{}, false
	}
	ns, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return HotCursor{}, false
	}
	id, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil {
		return HotCursor{}, false
	}
	return HotCursor{
		Layer:    layer,
		HotScore: score,
		FeedAt:   time.Unix(0, ns).UTC(),
		ID:       id,
	}, true
}

// itemMetrics 提取条目用于热度计算的四维互动计数。
func itemMetrics(it *Item) content.Metrics {
	return content.Metrics{
		Clicks:    it.ClickCount,
		Likes:     it.LikeCount,
		Replies:   it.ReplyCount,
		Favorites: it.FavoriteCount,
	}
}

// hotSortScore 返回某层在 ListHot 中的有效热度排序键：
// 仅 LayerNormal 按 hot_score 排序，其余层归零（退化为 feed_at DESC, id DESC）。
func hotSortScore(l Layer, hotScore float64) float64 {
	if l == LayerNormal {
		return hotScore
	}
	return 0
}
