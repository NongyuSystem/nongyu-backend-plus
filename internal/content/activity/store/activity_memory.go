package store

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/activity"
)

// ActivityMemoryRepo 是 activity.Repo 的内存实现（含内存版动态临时表），
// 供单测与无数据库环境使用，语义与 ActivityPGRepo 逐条对齐。
type ActivityMemoryRepo struct {
	mu     sync.RWMutex
	nowFn  func() time.Time
	nextID int64
	items  map[int64]*activity.Activity
	tables map[string]*memTempTable
}

type memTempTable struct {
	uniquePerUser bool
	nextID        int64
	rows          []*activity.TempRecord
	users         map[int64]bool
}

// NewActivityMemoryRepo 构造内存版活动仓储；now 为 nil 时默认 time.Now。
func NewActivityMemoryRepo(now func() time.Time) *ActivityMemoryRepo {
	if now == nil {
		now = time.Now
	}
	return &ActivityMemoryRepo{
		nowFn:  now,
		items:  make(map[int64]*activity.Activity),
		tables: make(map[string]*memTempTable),
	}
}

func (r *ActivityMemoryRepo) Create(_ context.Context, a *activity.Activity) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFn().UTC()
	r.nextID++
	a.ID = r.nextID
	a.CreatedAt = now
	a.UpdatedAt = now
	r.items[a.ID] = cloneActivity(a)
	return nil
}

func (r *ActivityMemoryRepo) Update(_ context.Context, a *activity.Activity) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[a.ID]
	if !ok || cur.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	now := r.nowFn().UTC()
	cur.Title = a.Title
	cur.Summary = a.Summary
	cur.Description = a.Description
	cur.Location = a.Location
	cur.StartsAt = a.StartsAt
	cur.EndsAt = a.EndsAt
	cur.Extra = cloneMap(a.Extra)
	cur.UpdatedAt = now
	a.UpdatedAt = now
	return nil
}

func (r *ActivityMemoryRepo) FindByID(_ context.Context, id int64) (*activity.Activity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	cur, ok := r.items[id]
	if !ok || cur.DeletedAt != nil {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return cloneActivity(cur), nil
}

func (r *ActivityMemoryRepo) ListPublished(_ context.Context, after activity.PageCursor, limit int) ([]*activity.Activity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	list := make([]*activity.Activity, 0, len(r.items))
	for _, a := range r.items {
		if a.DeletedAt != nil || a.Status != activity.StatusPublished {
			continue
		}
		if !after.Zero() && !afterPublishedCursor(a, after) {
			continue
		}
		list = append(list, cloneActivity(a))
	}
	sort.SliceStable(list, func(i, j int) bool {
		return activity.LessForPublished(list[i], list[j])
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (r *ActivityMemoryRepo) ListAdmin(_ context.Context, status activity.Status, after activity.PageCursor, limit int) ([]*activity.Activity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	list := make([]*activity.Activity, 0, len(r.items))
	for _, a := range r.items {
		if a.DeletedAt != nil {
			continue
		}
		if status != "" && a.Status != status {
			continue
		}
		if !after.Zero() && !afterAdminCursor(a, after) {
			continue
		}
		list = append(list, cloneActivity(a))
	}
	sort.SliceStable(list, func(i, j int) bool {
		return activity.LessForAdmin(list[i], list[j])
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (r *ActivityMemoryRepo) MarkDeleted(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[id]
	if !ok {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	if cur.DeletedAt != nil {
		return nil
	}
	t := at.UTC()
	cur.DeletedAt = &t
	cur.UpdatedAt = t
	return nil
}

func (r *ActivityMemoryRepo) SetCoverKey(_ context.Context, id int64, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[id]
	if !ok || cur.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	cur.CoverObjectKey = key
	cur.UpdatedAt = r.nowFn().UTC()
	return nil
}

func (r *ActivityMemoryRepo) SetDistPrefix(_ context.Context, id int64, prefix string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[id]
	if !ok || cur.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	cur.DistPrefix = prefix
	cur.UpdatedAt = r.nowFn().UTC()
	return nil
}

func (r *ActivityMemoryRepo) SetStatus(_ context.Context, id int64, status activity.Status, publishedAt *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[id]
	if !ok || cur.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	cur.Status = status
	cur.PublishedAt = cloneTimePtr(publishedAt)
	cur.UpdatedAt = r.nowFn().UTC()
	return nil
}

func (r *ActivityMemoryRepo) SetTempTable(_ context.Context, id int64, tableName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.items[id]
	if !ok || cur.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	cur.TempTableName = tableName
	cur.UpdatedAt = r.nowFn().UTC()
	return nil
}

// ---------- 动态临时表（内存模拟） ----------

func (r *ActivityMemoryRepo) EnsureTempTable(_ context.Context, tableName string, fields []activity.FieldSpec, uniquePerUser bool) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.tables[tableName]; !exists {
		r.tables[tableName] = &memTempTable{
			uniquePerUser: uniquePerUser,
			users:         make(map[int64]bool),
		}
	}
	return nil
}

func (r *ActivityMemoryRepo) InsertTempRecord(_ context.Context, tableName string, fields []activity.FieldSpec, userID int64, data map[string]any, now time.Time) (*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	tbl, ok := r.tables[tableName]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动临时表不存在")
	}
	if tbl.uniquePerUser && tbl.users[userID] {
		return nil, apperr.Errorf(apperr.CodeConflict, "您已提交过该活动表单，不能重复提交")
	}

	tbl.nextID++
	ts := now.UTC()
	rec := &activity.TempRecord{
		ID:        tbl.nextID,
		UserID:    userID,
		Data:      cloneMap(data),
		CreatedAt: ts,
		UpdatedAt: ts,
	}
	tbl.rows = append(tbl.rows, rec)
	tbl.users[userID] = true
	return cloneTempRecord(rec), nil
}

func (r *ActivityMemoryRepo) ListTempRecordsByUser(_ context.Context, tableName string, fields []activity.FieldSpec, userID int64, limit int) ([]*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	tbl, ok := r.tables[tableName]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动临时表不存在")
	}
	out := make([]*activity.TempRecord, 0)
	for i := len(tbl.rows) - 1; i >= 0; i-- {
		if tbl.rows[i].UserID != userID {
			continue
		}
		out = append(out, cloneTempRecord(tbl.rows[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *ActivityMemoryRepo) ListTempRecords(_ context.Context, tableName string, fields []activity.FieldSpec, afterID int64, limit int) ([]*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	tbl, ok := r.tables[tableName]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动临时表不存在")
	}
	out := make([]*activity.TempRecord, 0)
	for i := len(tbl.rows) - 1; i >= 0; i-- {
		row := tbl.rows[i]
		if afterID > 0 && row.ID >= afterID {
			continue
		}
		out = append(out, cloneTempRecord(row))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *ActivityMemoryRepo) TempRecordStats(_ context.Context, tableName string) (activity.RecordStats, error) {
	if !activity.ValidTempTableName(tableName) {
		return activity.RecordStats{}, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	tbl, ok := r.tables[tableName]
	if !ok {
		return activity.RecordStats{}, apperr.Errorf(apperr.CodeNotFound, "活动临时表不存在")
	}
	return activity.RecordStats{
		Total:       int64(len(tbl.rows)),
		UniqueUsers: int64(len(tbl.users)),
	}, nil
}

func (r *ActivityMemoryRepo) TruncateTempTable(_ context.Context, tableName string) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	tbl, ok := r.tables[tableName]
	if !ok {
		return apperr.Errorf(apperr.CodeNotFound, "活动临时表不存在")
	}
	tbl.rows = nil
	tbl.users = make(map[int64]bool)
	tbl.nextID = 0
	return nil
}

func (r *ActivityMemoryRepo) DropTempTable(_ context.Context, tableName string) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.tables, tableName)
	return nil
}

// HasTempTable 供测试断言内存临时表是否已创建或已被销毁。
func (r *ActivityMemoryRepo) HasTempTable(tableName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tables[tableName]
	return ok
}

// ---------- 辅助函数 ----------

func afterPublishedCursor(a *activity.Activity, c activity.PageCursor) bool {
	if !a.StartsAt.Equal(c.Time) {
		return a.StartsAt.Before(c.Time)
	}
	return a.ID < c.ID
}

func afterAdminCursor(a *activity.Activity, c activity.PageCursor) bool {
	if !a.CreatedAt.Equal(c.Time) {
		return a.CreatedAt.Before(c.Time)
	}
	return a.ID < c.ID
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneActivity(a *activity.Activity) *activity.Activity {
	cp := *a
	cp.PublishedAt = cloneTimePtr(a.PublishedAt)
	cp.DeletedAt = cloneTimePtr(a.DeletedAt)
	if len(a.TempSchema) > 0 {
		cp.TempSchema = make([]activity.FieldSpec, len(a.TempSchema))
		copy(cp.TempSchema, a.TempSchema)
	} else {
		cp.TempSchema = nil
	}
	cp.Extra = cloneMap(a.Extra)
	return &cp
}

func cloneTempRecord(rec *activity.TempRecord) *activity.TempRecord {
	cp := *rec
	cp.Data = cloneMap(rec.Data)
	return &cp
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch tv := v.(type) {
		case time.Time:
			out[k] = tv
		case map[string]any, []any:
			b, err := json.Marshal(tv)
			if err == nil {
				var dup any
				if json.Unmarshal(b, &dup) == nil {
					out[k] = dup
					continue
				}
			}
			out[k] = tv
		default:
			out[k] = tv
		}
	}
	return out
}

// 编译期确认：内存实现满足领域接口。
var _ activity.Repo = (*ActivityMemoryRepo)(nil)
