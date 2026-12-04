package store

import (
	"context"
	"sort"
	"sync"

	"nongyu-backend-plus/internal/school/sites"
)

// MemoryRepo 是 sites.Repo 的内存实现（本地开发/测试）。
type MemoryRepo struct {
	mu    sync.Mutex
	rows  map[int64]sites.Site
	steps map[int64][]sites.CookieStep
	seq   int64
}

func NewMemoryRepo() *MemoryRepo {
	return &MemoryRepo{rows: map[int64]sites.Site{}, steps: map[int64][]sites.CookieStep{}}
}

func (r *MemoryRepo) nextID() int64 { r.seq++; return r.seq }

func (r *MemoryRepo) sorted(filterEnabled bool) []sites.Site {
	out := make([]sites.Site, 0, len(r.rows))
	for _, s := range r.rows {
		if filterEnabled && !s.Enabled {
			continue
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (r *MemoryRepo) List(context.Context) ([]sites.Site, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sorted(true), nil
}

func (r *MemoryRepo) All(context.Context) ([]sites.Site, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sorted(false), nil
}

func (r *MemoryRepo) Get(_ context.Context, id int64) (sites.Site, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.rows[id]
	if !ok {
		return sites.Site{}, sites.ErrNotFound
	}
	return s, nil
}

func (r *MemoryRepo) Create(_ context.Context, s *sites.Site) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.ID = r.nextID()
	r.rows[s.ID] = *s
	return nil
}

func (r *MemoryRepo) Update(_ context.Context, s *sites.Site) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[s.ID]; !ok {
		return sites.ErrNotFound
	}
	r.rows[s.ID] = *s
	return nil
}

func (r *MemoryRepo) Delete(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[id]; !ok {
		return sites.ErrNotFound
	}
	delete(r.rows, id)
	delete(r.steps, id)
	return nil
}

func (r *MemoryRepo) GetSteps(_ context.Context, id int64) ([]sites.CookieStep, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := r.steps[id]
	out := make([]sites.CookieStep, len(rows))
	copy(out, rows)
	return out, nil
}

func (r *MemoryRepo) SetSteps(_ context.Context, id int64, steps []sites.CookieStep) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]sites.CookieStep, len(steps))
	copy(cp, steps)
	r.steps[id] = cp
	return nil
}

var _ sites.Repo = (*MemoryRepo)(nil)
