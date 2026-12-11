package feed

// 内存实现：让 feed 的全部逻辑（排序、游标、筛选、搜索）在不依赖 PG 的
// 情况下可测。与 store/feed_pg.go 的行为必须一致，由 feed_test.go 锁住。
//
// 为什么值得写第二个实现：排序与游标是 content 流最容易错的地方
// （三元组 DESC、NULL 处理、同时间多行的稳定性），而这些错误在 PG 里
// 只能靠起数据库才发现。内存实现让它们能在普通 go test 里被覆盖。

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"nongyu-backend-plus/internal/content"
)

// MemoryRepo 是 Repo 的内存实现（仅测试与本地开发）。
type MemoryRepo struct {
	mu     sync.RWMutex
	items  map[int64]*Item
	nextID int64
	now    func() time.Time
}

// NewMemoryRepo 构造内存实现。
func NewMemoryRepo() *MemoryRepo {
	return &MemoryRepo{
		items: make(map[int64]*Item),
		now:   time.Now,
	}
}

// WithClock 注入时钟（测试用）。
func (r *MemoryRepo) WithClock(now func() time.Time) *MemoryRepo {
	r.now = now
	return r
}

// Upsert 按 (source_type, source_id) 幂等写入。
func (r *MemoryRepo) Upsert(_ context.Context, it *Item) error {
	if it == nil {
		return ErrInvalidItem
	}
	if err := it.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// 找已有的同源条目
	for id, existing := range r.items {
		if existing.SourceType == it.SourceType && existing.SourceID == it.SourceID {
			cp := *it
			cp.ID = id // 保留原 ID，模拟 PG 的 upsert 语义
			// 保留已有互动计数与热度分（与 PG ON CONFLICT DO UPDATE 不覆盖统计列对齐）
			cp.ClickCount = existing.ClickCount
			cp.LikeCount = existing.LikeCount
			cp.FavoriteCount = existing.FavoriteCount
			cp.ReplyCount = existing.ReplyCount
			cp.HotScore = existing.HotScore
			r.items[id] = &cp
			it.ID = id
			it.HotScore = cp.HotScore
			return nil
		}
	}
	r.nextID++
	cp := *it
	cp.ID = r.nextID
	if cp.HotScore == 0 {
		cp.HotScore = content.HotScore(itemMetrics(&cp), r.now().Sub(cp.FeedAt), SourcePrior(cp.SourceType))
	}
	r.items[cp.ID] = &cp
	it.ID = cp.ID
	it.HotScore = cp.HotScore
	return nil
}

// InsertOnly 只新增不覆盖，语义与 PG 实现一致（见 store/feed_pg.go）。
//
// 内存实现与 PG 必须逐字对齐：任何一处语义不同，
// 测试（跑内存）与线上（跑 PG）就会分叉。
func (r *MemoryRepo) InsertOnly(_ context.Context, it *Item) (bool, int, error) {
	if it == nil {
		return false, 0, ErrInvalidItem
	}
	if err := it.Validate(); err != nil {
		return false, 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// 已存在：只累加冲突计数，内容一个字都不改。
	for id, existing := range r.items {
		if existing.SourceType == it.SourceType && existing.SourceID == it.SourceID {
			existing.ConflictCount++
			it.ID = id
			it.ConflictCount = existing.ConflictCount
			return false, existing.ConflictCount, nil
		}
	}

	r.nextID++
	cp := *it
	cp.ID = r.nextID
	if cp.ReviewStatus == "" {
		cp.ReviewStatus = "pending"
	}
	if cp.HotScore == 0 {
		cp.HotScore = content.HotScore(itemMetrics(&cp), r.now().Sub(cp.FeedAt), SourcePrior(cp.SourceType))
	}
	r.items[cp.ID] = &cp
	it.ID = cp.ID
	it.ConflictCount = cp.ConflictCount
	it.HotScore = cp.HotScore
	return true, cp.ConflictCount, nil
}

// List 按 Query 取一页，排序与过滤与 PG 实现一致。
//
// 分层规则见 layer.go 的 LayerOf / ShouldShow：
// 内存与 PG 是两套写法，任何一处语义不同都会让测试与线上不符。
func (r *MemoryRepo) List(_ context.Context, q Query, after Cursor, limit int) ([]*Item, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	now := r.now()
	hasKeyword := strings.TrimSpace(q.Keyword) != ""

	var out []*Item
	for _, it := range r.items {
		// 注意：内存实现用 map delete 表示删除，没有 DeletedAt 字段，
		// 所以这里不需要判 deleted_at（PG 实现要判）。
		// 过期过滤**只作用于推荐场景**（无搜索），与 PG 实现一致。
		// 搜索要找历史上存在过的内容，不能被 expires_at 挡掉。
		if !hasKeyword {
			if it.ExpiresAt != nil && !it.ExpiresAt.After(now) {
				continue
			}
		}
		// A 方案：无搜索时排除已截止超过 24 小时的二课帖
		if !ShouldShow(it, now, hasKeyword) {
			continue
		}
		// 筛选
		if q.Source != "" && it.SourceType != q.Source {
			continue
		}
		if q.Pinned != nil && it.Pinned != *q.Pinned {
			continue
		}
		if !q.From.IsZero() && it.FeedAt.Before(q.From) {
			continue
		}
		if !q.To.IsZero() && it.FeedAt.After(q.To) {
			continue
		}
		// 搜索（不区分大小写的子串，与 PG 的 ILIKE 对齐）
		if kw := strings.TrimSpace(q.Keyword); kw != "" {
			if !strings.Contains(strings.ToLower(it.SearchText), strings.ToLower(kw)) {
				continue
			}
		}
		// 游标：四元组
		if !after.Zero() && !afterLess(it, now, after) {
			continue
		}
		out = append(out, it)
	}

	// 排序：layer ASC, feed_at DESC, id DESC
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		la, lb := LayerOf(a, now), LayerOf(b, now)
		if la != lb {
			return la < lb
		}
		if !a.FeedAt.Equal(b.FeedAt) {
			return a.FeedAt.After(b.FeedAt)
		}
		return a.ID > b.ID
	})

	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return out, hasMore, nil
}

// afterLess 判断 it 是否严格排在游标之后（与 SQL 的四元组条件等价）。
func afterLess(it *Item, now time.Time, c Cursor) bool {
	l := int(LayerOf(it, now))
	if l != c.Layer {
		return l > c.Layer // layer 更大 = 更靠后
	}
	if !it.FeedAt.Equal(c.FeedAt) {
		return it.FeedAt.Before(c.FeedAt)
	}
	return it.ID < c.ID
}

// FindByID 取单条。
func (r *MemoryRepo) FindByID(_ context.Context, id int64) (*Item, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	it, ok := r.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *it
	return &cp, nil
}

// FindBySource 按 (来源类型, 上游 id) 取单条。
func (r *MemoryRepo) FindBySource(_ context.Context, st SourceType, sourceID int64) (*Item, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, it := range r.items {
		if it.SourceType == st && it.SourceID == sourceID {
			cp := *it
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

// MarkDeleted 软删。
// MarkDeleted 软删（幂等）。
//
// 内存实现直接删 map 条目（与 PG 的保留行 + deleted_at 不同）：
// 内存仓储只用于测试与本地开发，没有历史统计需求。
// 两种实现对外都表现为「FindByID 取不到」，语义一致。
func (r *MemoryRepo) MarkDeleted(_ context.Context, id int64, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, id)
	return nil
}

// DeleteBySource 按来源软删。
func (r *MemoryRepo) DeleteBySource(_ context.Context, st SourceType, sourceID int64, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, it := range r.items {
		if it.SourceType == st && it.SourceID == sourceID {
			delete(r.items, id)
		}
	}
	return nil
}

// ListHot 按热度取一页，排序与过滤与 PG 实现逐字对齐。
func (r *MemoryRepo) ListHot(_ context.Context, q Query, after HotCursor, limit int) ([]*Item, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	now := r.now()
	hasKeyword := strings.TrimSpace(q.Keyword) != ""

	var out []*Item
	for _, it := range r.items {
		if !hasKeyword {
			if it.ExpiresAt != nil && !it.ExpiresAt.After(now) {
				continue
			}
		}
		if !ShouldShow(it, now, hasKeyword) {
			continue
		}
		if q.Source != "" && it.SourceType != q.Source {
			continue
		}
		if q.Pinned != nil && it.Pinned != *q.Pinned {
			continue
		}
		if !q.From.IsZero() && it.FeedAt.Before(q.From) {
			continue
		}
		if !q.To.IsZero() && it.FeedAt.After(q.To) {
			continue
		}
		if kw := strings.TrimSpace(q.Keyword); kw != "" {
			if !strings.Contains(strings.ToLower(it.SearchText), strings.ToLower(kw)) {
				continue
			}
		}
		if !after.Zero() && !afterHotLess(it, now, after) {
			continue
		}
		cp := *it
		out = append(out, &cp)
	}

	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		la, lb := LayerOf(a, now), LayerOf(b, now)
		if la != lb {
			return la < lb
		}
		sa, sb := hotSortScore(la, a.HotScore), hotSortScore(lb, b.HotScore)
		if sa != sb {
			return sa > sb
		}
		if !a.FeedAt.Equal(b.FeedAt) {
			return a.FeedAt.After(b.FeedAt)
		}
		return a.ID > b.ID
	})

	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return out, hasMore, nil
}

// afterHotLess 判断 it 是否严格排在热度游标之后（与 PG ListHot WHERE 条件等价）。
func afterHotLess(it *Item, now time.Time, c HotCursor) bool {
	l := LayerOf(it, now)
	cl := Layer(c.Layer)
	if l != cl {
		return l > cl
	}
	sc := hotSortScore(l, it.HotScore)
	csc := hotSortScore(cl, c.HotScore)
	if sc != csc {
		return sc < csc
	}
	if !it.FeedAt.Equal(c.FeedAt) {
		return it.FeedAt.Before(c.FeedAt)
	}
	return it.ID < c.ID
}

// UpdateMetricsBySource 更新同源条目的四维互动计数并重算 hot_score。
func (r *MemoryRepo) UpdateMetricsBySource(_ context.Context, st SourceType, sourceID int64, m content.Metrics, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m.Clicks < 0 {
		m.Clicks = 0
	}
	if m.Likes < 0 {
		m.Likes = 0
	}
	if m.Replies < 0 {
		m.Replies = 0
	}
	if m.Favorites < 0 {
		m.Favorites = 0
	}
	for _, it := range r.items {
		if it.SourceType == st && it.SourceID == sourceID {
			it.ClickCount = m.Clicks
			it.LikeCount = m.Likes
			it.FavoriteCount = m.Favorites
			it.ReplyCount = m.Replies
			it.HotScore = content.HotScore(m, now.Sub(it.FeedAt), SourcePrior(st))
			return nil
		}
	}
	return nil
}

// IncrementClick 对未删行 click_count + 1 并重算 hot_score。
func (r *MemoryRepo) IncrementClick(_ context.Context, id int64, now time.Time) (*Item, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	it, ok := r.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	it.ClickCount++
	it.HotScore = content.HotScore(itemMetrics(it), now.Sub(it.FeedAt), SourcePrior(it.SourceType))
	cp := *it
	return &cp, nil
}

// RecomputeHotScores 批量重算 feed_at >= now - window 的未删行 hot_score。
func (r *MemoryRepo) RecomputeHotScores(_ context.Context, now time.Time, window time.Duration) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var since time.Time
	if window > 0 {
		since = now.Add(-window)
	}
	var n int64
	for _, it := range r.items {
		if !since.IsZero() && it.FeedAt.Before(since) {
			continue
		}
		it.HotScore = content.HotScore(itemMetrics(it), now.Sub(it.FeedAt), SourcePrior(it.SourceType))
		n++
	}
	return n, nil
}
