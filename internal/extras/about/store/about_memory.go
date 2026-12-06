package store

import (
	"context"
	"sort"
	"sync"

	"nongyu-backend-plus/internal/extras/about"
)

// AboutMemoryRepo 是 about.Repo 的内存实现。
//
// 用途：装配层在没有 DATABASE_URL 时用它（本地开发），以及域的 HTTP
// 集成测用它——不必起 PG。
//
// 它不是 PG 的等价物：不做持久化；但四条排序口径用同一组比较函数
// 严格执行，与 PG 实现的 ORDER BY 逐条对齐，避免内存测假绿。
type AboutMemoryRepo struct {
	mu           sync.Mutex
	history      []about.HistoryRecord
	honors       []about.Honor
	contributors []about.Contributor
	agreements   []about.Agreement
	seq          int64
}

// NewAboutMemoryRepo 构造空的内存仓储（内容由管理端写入或测试预置）。
func NewAboutMemoryRepo() *AboutMemoryRepo {
	return &AboutMemoryRepo{}
}

func (r *AboutMemoryRepo) nextID() int64 {
	r.seq++
	return r.seq
}

// CreateHistoryItem 实现 about.Repo。
func (r *AboutMemoryRepo) CreateHistoryItem(_ context.Context, rec *about.HistoryRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec.ID = r.nextID()
	cp := *rec
	r.history = append(r.history, cp)
	// 回填给调用方（与 PG 的 RETURNING id 同语义）。
	rec.ID = cp.ID
	return nil
}

// UpdateHistoryItem 实现 about.Repo。
func (r *AboutMemoryRepo) UpdateHistoryItem(_ context.Context, rec *about.HistoryRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.history {
		if r.history[i].ID == rec.ID {
			r.history[i] = *rec
			return nil
		}
	}
	return about.ErrNotFound
}

// DeleteHistoryItem 实现 about.Repo。
func (r *AboutMemoryRepo) DeleteHistoryItem(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, it := range r.history {
		if it.ID == id {
			r.history = append(r.history[:i], r.history[i+1:]...)
			return nil
		}
	}
	return about.ErrNotFound
}

// HistoryItems 实现 about.Repo：按 (MajorSort 倒序, MajorTitle 升序,
// VersionCode 倒序, SortOrder 倒序) 返回。
func (r *AboutMemoryRepo) HistoryItems(_ context.Context) ([]about.HistoryRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]about.HistoryRecord, len(r.history))
	copy(out, r.history)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.MajorSort != b.MajorSort {
			return a.MajorSort > b.MajorSort
		}
		if a.MajorTitle != b.MajorTitle {
			return a.MajorTitle < b.MajorTitle
		}
		if a.VersionCode != b.VersionCode {
			return a.VersionCode > b.VersionCode
		}
		return a.SortOrder > b.SortOrder
	})
	return out, nil
}

// CreateHonor 实现 about.Repo。
func (r *AboutMemoryRepo) CreateHonor(_ context.Context, h *about.Honor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	h.ID = r.nextID()
	cp := *h
	r.honors = append(r.honors, cp)
	h.ID = cp.ID
	return nil
}

// UpdateHonor 实现 about.Repo。
func (r *AboutMemoryRepo) UpdateHonor(_ context.Context, h *about.Honor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.honors {
		if r.honors[i].ID == h.ID {
			r.honors[i] = *h
			return nil
		}
	}
	return about.ErrNotFound
}

// DeleteHonor 实现 about.Repo。
func (r *AboutMemoryRepo) DeleteHonor(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, it := range r.honors {
		if it.ID == id {
			r.honors = append(r.honors[:i], r.honors[i+1:]...)
			return nil
		}
	}
	return about.ErrNotFound
}

// Honors 实现 about.Repo：按 (SortOrder, ID) 升序。
func (r *AboutMemoryRepo) Honors(_ context.Context) ([]about.Honor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]about.Honor, len(r.honors))
	copy(out, r.honors)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// CreateContributor 实现 about.Repo。
func (r *AboutMemoryRepo) CreateContributor(_ context.Context, p *about.Contributor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p.ID = r.nextID()
	cp := *p
	r.contributors = append(r.contributors, cp)
	p.ID = cp.ID
	return nil
}

// UpdateContributor 实现 about.Repo。
func (r *AboutMemoryRepo) UpdateContributor(_ context.Context, p *about.Contributor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.contributors {
		if r.contributors[i].ID == p.ID {
			r.contributors[i] = *p
			return nil
		}
	}
	return about.ErrNotFound
}

// DeleteContributor 实现 about.Repo。
func (r *AboutMemoryRepo) DeleteContributor(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, it := range r.contributors {
		if it.ID == id {
			r.contributors = append(r.contributors[:i], r.contributors[i+1:]...)
			return nil
		}
	}
	return about.ErrNotFound
}

// Contributors 实现 about.Repo：按 (分组权重, SortOrder, ID) 升序。
func (r *AboutMemoryRepo) Contributors(_ context.Context) ([]about.Contributor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]about.Contributor, len(r.contributors))
	copy(out, r.contributors)
	sort.SliceStable(out, func(i, j int) bool {
		gi, gj := about.GroupOrder(out[i].Group), about.GroupOrder(out[j].Group)
		if gi != gj {
			return gi < gj
		}
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// UpsertAgreement 实现 about.Repo：按 key 覆盖同一条，不新增。
func (r *AboutMemoryRepo) UpsertAgreement(_ context.Context, a *about.Agreement) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.agreements {
		if r.agreements[i].Key == a.Key {
			r.agreements[i] = *a
			return nil
		}
	}
	r.agreements = append(r.agreements, *a)
	return nil
}

// Agreements 实现 about.Repo：必需在前、可选在后，同类按 key 升序。
func (r *AboutMemoryRepo) Agreements(_ context.Context) ([]about.Agreement, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]about.Agreement, len(r.agreements))
	copy(out, r.agreements)
	sort.SliceStable(out, func(i, j int) bool {
		ri := out[i].Kind == about.AgreementKindRequired
		rj := out[j].Kind == about.AgreementKindRequired
		if ri != rj {
			return ri
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// Seed 预置一批内容（仅测试与本地开发用；生产走 PG 与迁移种子）。
func (r *AboutMemoryRepo) Seed(history []about.HistoryRecord, honors []about.Honor, people []about.Contributor, agreements []about.Agreement) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range history {
		h.ID = r.nextID()
		r.history = append(r.history, h)
	}
	for _, h := range honors {
		h.ID = r.nextID()
		r.honors = append(r.honors, h)
	}
	for _, p := range people {
		p.ID = r.nextID()
		r.contributors = append(r.contributors, p)
	}
	for _, a := range agreements {
		r.agreements = append(r.agreements, a)
	}
}
