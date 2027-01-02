package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"nongyu-backend-plus/internal/school/jiaowu"
)

// CatalogMemoryRepo 是 jiaowu.CatalogRepo 的内存实现（本地/测试用）。
type CatalogMemoryRepo struct {
	mu   sync.RWMutex
	rows map[string]map[string]jiaowu.CatalogCourse // semester -> courseCode -> course
}

// NewCatalogMemoryRepo 构造内存开课目录仓储。
func NewCatalogMemoryRepo() *CatalogMemoryRepo {
	return &CatalogMemoryRepo{rows: map[string]map[string]jiaowu.CatalogCourse{}}
}

// UpsertBatch 实现 jiaowu.CatalogRepo。
func (r *CatalogMemoryRepo) UpsertBatch(_ context.Context, semester string, items []jiaowu.CatalogCourse, replaceSemester bool, now time.Time) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if replaceSemester || r.rows[semester] == nil {
		r.rows[semester] = map[string]jiaowu.CatalogCourse{}
	}
	bucket := r.rows[semester]
	for _, it := range items {
		it.Semester = semester
		it.SyncedAt = now
		bucket[it.CourseCode] = it
	}
	return len(items), nil
}

// Query 实现 jiaowu.CatalogRepo。
func (r *CatalogMemoryRepo) Query(_ context.Context, q jiaowu.CatalogQuery) (jiaowu.CatalogPage, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	sem := q.Semester
	if sem == "" {
		sem = r.latestSemesterLocked()
	}
	page := q.Page
	if page <= 0 {
		page = 1
	}
	limit := q.Limit
	if limit <= 0 {
		limit = jiaowu.DefaultCatalogLimit
	}
	out := jiaowu.CatalogPage{
		Semester: sem,
		Page:     page,
		Limit:    limit,
		Items:    []jiaowu.CatalogCourse{},
	}
	bucket := r.rows[sem]
	if len(bucket) == 0 {
		return out, nil
	}

	kw := strings.ToLower(strings.TrimSpace(q.Keyword))
	var matched []jiaowu.CatalogCourse
	var latestSync time.Time
	for _, it := range bucket {
		if it.SyncedAt.After(latestSync) {
			latestSync = it.SyncedAt
		}
		if q.Campus != "" && it.Campus != q.Campus {
			continue
		}
		if q.Category != "" && it.Category != q.Category {
			continue
		}
		if q.CourseType != "" && it.CourseType != q.CourseType {
			continue
		}
		if q.OnlyAvailable && it.RemainingCount <= 0 {
			continue
		}
		if kw != "" {
			if !strings.Contains(strings.ToLower(it.CourseName), kw) &&
				!strings.Contains(strings.ToLower(it.Teacher), kw) &&
				!strings.Contains(strings.ToLower(it.CourseCode), kw) &&
				!strings.Contains(strings.ToLower(it.Department), kw) {
				continue
			}
		}
		matched = append(matched, it)
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].CourseCode < matched[j].CourseCode
	})
	out.Total = len(matched)
	if !latestSync.IsZero() {
		out.SyncedAt = latestSync.UTC().Format(time.RFC3339)
	}
	start := (page - 1) * limit
	if start >= len(matched) {
		return out, nil
	}
	end := start + limit
	if end > len(matched) {
		end = len(matched)
	}
	out.Items = matched[start:end]
	return out, nil
}

// Meta 实现 jiaowu.CatalogRepo。
func (r *CatalogMemoryRepo) Meta(_ context.Context, semester string) (jiaowu.CatalogMeta, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	sems := make([]string, 0, len(r.rows))
	for s, b := range r.rows {
		if len(b) > 0 {
			sems = append(sems, s)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(sems)))

	sem := semester
	if sem == "" && len(sems) > 0 {
		sem = sems[0]
	}
	meta := jiaowu.CatalogMeta{
		Semester:    sem,
		Semesters:   sems,
		Campuses:    []string{},
		Categories:  []string{},
		CourseTypes: []string{},
	}
	bucket := r.rows[sem]
	if len(bucket) == 0 {
		return meta, nil
	}
	campusSet := map[string]bool{}
	catSet := map[string]bool{}
	typeSet := map[string]bool{}
	var latestSync time.Time
	for _, it := range bucket {
		if it.SyncedAt.After(latestSync) {
			latestSync = it.SyncedAt
		}
		if it.Campus != "" {
			campusSet[it.Campus] = true
		}
		if it.Category != "" {
			catSet[it.Category] = true
		}
		if it.CourseType != "" {
			typeSet[it.CourseType] = true
		}
	}
	meta.Total = len(bucket)
	meta.Campuses = sortedKeys(campusSet)
	meta.Categories = sortedKeys(catSet)
	meta.CourseTypes = sortedKeys(typeSet)
	if !latestSync.IsZero() {
		meta.SyncedAt = latestSync.UTC().Format(time.RFC3339)
	}
	return meta, nil
}

func (r *CatalogMemoryRepo) latestSemesterLocked() string {
	var best string
	for s, b := range r.rows {
		if len(b) > 0 && s > best {
			best = s
		}
	}
	return best
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
