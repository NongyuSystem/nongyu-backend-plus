package feed

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"nongyu-backend-plus/internal/content"
)

const (
	// recommendCandidateMin 是推荐首页最少拉取的候选条数，用于轻量偏好重排与同源打散。
	recommendCandidateMin = 60
	// recommendMaxConsecutiveSource 是同一种 SourceType 在 LayerNormal 内允许连续出现的最大条数。
	recommendMaxConsecutiveSource = 3
	// recommendAffinityCap 是用户偏好分上限（对应最高 1 + 0.25*2.0 = 1.5 倍加权）。
	recommendAffinityCap = 2.0
	// recommendAffinityWeight 是用户偏好分的加权系数。
	recommendAffinityWeight = 0.25
)

// HotPage 是一页按热度/推荐排序的流内容。
type HotPage struct {
	Items   []*Item
	Next    HotCursor
	HasMore bool
}

// SyncMetrics 按来源同步四维互动计数并重算 hot_score（供帖子域等写路径旁路调用）。
func (s *Service) SyncMetrics(ctx context.Context, st SourceType, sourceID int64, m content.Metrics) error {
	return s.repo.UpdateMetricsBySource(ctx, st, sourceID, m, s.now())
}

// RecomputeHotScores 批量重算时间窗口内未删条目的 hot_score，返回更新行数。
func (s *Service) RecomputeHotScores(ctx context.Context, window time.Duration) (int64, error) {
	return s.repo.RecomputeHotScores(ctx, s.now(), window)
}

// ListHot 按热度排序取一页内容流。
//
// 保留 LayerPinned / LayerHot / LayerNormal / LayerCold 分层与过期过滤，
// 在 LayerNormal 内按 hot_score DESC, feed_at DESC, id DESC 排序。
func (s *Service) ListHot(ctx context.Context, q Query, cursorRaw string, limit int) (HotPage, error) {
	var page HotPage

	limit = normalizeLimit(limit)
	if err := validateQuerySource(&q); err != nil {
		return page, err
	}

	after := HotCursor{}
	if raw := strings.TrimSpace(cursorRaw); raw != "" {
		c, ok := DecodeHotCursor(raw)
		if !ok {
			return page, ErrInvalidCursor
		}
		after = c
	}

	items, hasMore, err := s.repo.ListHot(ctx, q, after, limit)
	if err != nil {
		return page, err
	}
	page.Items = items
	page.HasMore = hasMore

	now := s.now()
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		layer := LayerOf(last, now)
		page.Next = HotCursor{
			Layer:    int(layer),
			HotScore: hotSortScore(layer, last.HotScore),
			FeedAt:   last.FeedAt,
			ID:       last.ID,
		}
	}
	return page, nil
}

// ListRecommend 按推荐序取一页内容流：
//   - 带搜索词或翻第 2 页及以后：直接走 ListHot，保证检索相关性与游标稳定；
//   - 首页（cursorRaw == ""）：拉取 max(60, limit) 条热度候选，
//     保留 LayerPinned / LayerHot 置顶，对 LayerNormal 做用户偏好轻量加权（封顶 1.5 倍）
//     与同源打散（同来源连续不超过 3 条），拼接后截取前 limit 条并构造 HotCursor。
func (s *Service) ListRecommend(ctx context.Context, userID int64, q Query, cursorRaw string, limit int) (HotPage, error) {
	if strings.TrimSpace(q.Keyword) != "" || strings.TrimSpace(cursorRaw) != "" {
		return s.ListHot(ctx, q, cursorRaw, limit)
	}

	var page HotPage
	limit = normalizeLimit(limit)
	if err := validateQuerySource(&q); err != nil {
		return page, err
	}

	candidateLimit := recommendCandidateMin
	if limit > candidateLimit {
		candidateLimit = limit
	}

	candidates, underlyingHasMore, err := s.repo.ListHot(ctx, q, HotCursor{}, candidateLimit)
	if err != nil {
		return page, err
	}

	now := s.now()
	var pinned, hot, normal, cold []*Item
	for _, it := range candidates {
		switch LayerOf(it, now) {
		case LayerPinned:
			pinned = append(pinned, it)
		case LayerHot:
			hot = append(hot, it)
		case LayerNormal:
			normal = append(normal, it)
		default:
			cold = append(cold, it)
		}
	}

	// 1. 用户偏好轻量加权（无画像或无偏好记录时保持原 HotScore 顺序）
	if userID > 0 && s.affinity != nil && len(normal) > 1 {
		affList, aerr := s.affinity.ListByUser(ctx, userID)
		if aerr != nil {
			if s.logger != nil {
				s.logger.Warn("推荐读取用户偏好失败，降级为纯热度序",
					"userId", userID, "err", aerr.Error())
			}
		} else if len(affList) > 0 {
			affMap := make(map[SourceType]float64, len(affList))
			for _, a := range affList {
				sc := a.Score()
				if sc > 0 {
					affMap[a.SourceType] = sc
				}
			}
			if len(affMap) > 0 {
				scores := make(map[int64]float64, len(normal))
				for _, it := range normal {
					affScore := affMap[it.SourceType]
					if affScore > recommendAffinityCap {
						affScore = recommendAffinityCap
					}
					scores[it.ID] = it.HotScore * (1.0 + recommendAffinityWeight*affScore)
				}
				sort.SliceStable(normal, func(i, j int) bool {
					return scores[normal[i].ID] > scores[normal[j].ID]
				})
			}
		}
	}

	// 2. 同源打散：同一 SourceType 连续不超过 3 条（找不到不同来源时顺延）
	normal = diversifyBySource(normal, recommendMaxConsecutiveSource)

	merged := make([]*Item, 0, len(candidates))
	merged = append(merged, pinned...)
	merged = append(merged, hot...)
	merged = append(merged, normal...)
	merged = append(merged, cold...)

	hasMore := len(merged) > limit || underlyingHasMore
	if len(merged) > limit {
		merged = merged[:limit]
	}

	page.Items = merged
	page.HasMore = hasMore
	if hasMore && len(merged) > 0 {
		last := merged[len(merged)-1]
		layer := LayerOf(last, now)
		page.Next = HotCursor{
			Layer:    int(layer),
			HotScore: hotSortScore(layer, last.HotScore),
			FeedAt:   last.FeedAt,
			ID:       last.ID,
		}
	}
	return page, nil
}

// diversifyBySource 对条目列表做稳定打散，确保同一种 SourceType 连续出现不超过 maxRun 条。
// 当剩余条目全部与连续尾部同源时顺延输出，保持相对顺序不变。
func diversifyBySource(items []*Item, maxRun int) []*Item {
	if maxRun <= 0 || len(items) <= maxRun {
		return items
	}
	remaining := make([]*Item, len(items))
	copy(remaining, items)
	out := make([]*Item, 0, len(items))

	for len(remaining) > 0 {
		pickIdx := 0
		if len(out) >= maxRun {
			blocked := out[len(out)-1].SourceType
			allSame := true
			for k := 2; k <= maxRun; k++ {
				if out[len(out)-k].SourceType != blocked {
					allSame = false
					break
				}
			}
			if allSame {
				for idx, cand := range remaining {
					if cand.SourceType != blocked {
						pickIdx = idx
						break
					}
				}
			}
		}
		out = append(out, remaining[pickIdx])
		remaining = append(remaining[:pickIdx], remaining[pickIdx+1:]...)
	}
	return out
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

func validateQuerySource(q *Query) error {
	if rawSource := strings.TrimSpace(string(q.Source)); rawSource != "" {
		st, ok := ParseSource(rawSource)
		if !ok {
			return fmt.Errorf("%w：%q", ErrInvalidSource, rawSource)
		}
		q.Source = st
	}
	return nil
}
