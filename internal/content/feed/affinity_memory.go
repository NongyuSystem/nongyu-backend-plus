package feed

// 画像存储的内存实现（测试与本地开发用）。

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryAffinityRepo 是 AffinityRepo 的内存实现。
type MemoryAffinityRepo struct {
	mu   sync.RWMutex
	data map[int64]map[SourceType]*Affinity
	now  func() time.Time
}

// NewMemoryAffinityRepo 构造内存实现。
func NewMemoryAffinityRepo() *MemoryAffinityRepo {
	return &MemoryAffinityRepo{
		data: make(map[int64]map[SourceType]*Affinity),
		now:  time.Now,
	}
}

// WithClock 注入时钟。
func (r *MemoryAffinityRepo) WithClock(now func() time.Time) *MemoryAffinityRepo {
	r.now = now
	return r
}

// Get 取一条偏好；不存在返回 ErrNotFound。
func (r *MemoryAffinityRepo) Get(_ context.Context, userID int64, st SourceType) (Affinity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if byType, ok := r.data[userID]; ok {
		if a, ok := byType[st]; ok {
			return *a, nil
		}
	}
	return Affinity{}, ErrNotFound
}

// ListByUser 取全部偏好，按 Score 降序（与 PG 实现的索引顺序一致）。
func (r *MemoryAffinityRepo) ListByUser(_ context.Context, userID int64) ([]Affinity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	byType := r.data[userID]
	out := make([]Affinity, 0, len(byType))
	for _, a := range byType {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := out[i].Score(), out[j].Score()
		if si != sj {
			return si > sj
		}
		// 同分按类型名排序，保证结果确定（否则 map 遍历顺序会让结果抖动）。
		return out[i].SourceType < out[j].SourceType
	})
	return out, nil
}

// Upsert 写入/更新。
func (r *MemoryAffinityRepo) Upsert(_ context.Context, a Affinity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data[a.UserID] == nil {
		r.data[a.UserID] = make(map[SourceType]*Affinity)
	}
	cp := a
	if cp.ComputedAt.IsZero() {
		cp.ComputedAt = r.now()
	}
	r.data[a.UserID][a.SourceType] = &cp
	return nil
}

// AddClick 原子累加点击分数。
func (r *MemoryAffinityRepo) AddClick(_ context.Context, userID int64, st SourceType, at time.Time, amount float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data[userID] == nil {
		r.data[userID] = make(map[SourceType]*Affinity)
	}
	a, ok := r.data[userID][st]
	if !ok {
		a = &Affinity{UserID: userID, SourceType: st, ComputedAt: r.now()}
		r.data[userID][st] = a
	}
	a.ClickScore += amount
	atCopy := at
	a.LastClickAt = &atCopy
	return nil
}

// AddEngage 累加互动次数。
func (r *MemoryAffinityRepo) AddEngage(_ context.Context, userID int64, st SourceType) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data[userID] == nil {
		r.data[userID] = make(map[SourceType]*Affinity)
	}
	a, ok := r.data[userID][st]
	if !ok {
		a = &Affinity{UserID: userID, SourceType: st, ComputedAt: r.now()}
		r.data[userID][st] = a
	}
	a.EngageCount++
	return nil
}

// AddMajorMatch 累加专业匹配次数。
func (r *MemoryAffinityRepo) AddMajorMatch(_ context.Context, userID int64, st SourceType, n int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data[userID] == nil {
		r.data[userID] = make(map[SourceType]*Affinity)
	}
	a, ok := r.data[userID][st]
	if !ok {
		a = &Affinity{UserID: userID, SourceType: st, ComputedAt: r.now()}
		r.data[userID][st] = a
	}
	a.MajorMatch += n
	return nil
}
