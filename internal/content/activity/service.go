package activity

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

const (
	maxTitleRunes = 200
	defaultLimit  = 20
	maxLimit      = 100
	maxRecLimit   = 200
)

// Options 汇总构造 Service 所需的外部依赖。
type Options struct {
	Repo        Repo
	ObjectStore platform.ObjectStore
	Clock       platform.Clock
}

// FeedEvent 是活动发布时同步给信息流（feed）域的事件载荷。
type FeedEvent struct {
	ID       int64
	Title    string
	Summary  string
	CoverURL string
	Location string
	StartsAt time.Time
	EndsAt   time.Time
}

// FeedHook 是活动域通知外部信息流的回调接口。
//
// 由装配层注入具体实现，避免活动域直接 import feed 域。
type FeedHook interface {
	ActivityPublished(ctx context.Context, ev FeedEvent)
	ActivityRemoved(ctx context.Context, activityID int64)
}

// Service 是「农屿活动」的应用服务。
type Service struct {
	repo  Repo
	store platform.ObjectStore
	clock platform.Clock

	hookMu sync.RWMutex
	hook   FeedHook
}

// New 构造活动服务；Clock 为 nil 时回落到真实系统时钟。
func New(opts Options) *Service {
	clk := opts.Clock
	if clk == nil {
		clk = platform.NewRealClock()
	}
	return &Service{
		repo:  opts.Repo,
		store: opts.ObjectStore,
		clock: clk,
	}
}

// SetFeedHook 注册或替换信息流同步钩子（并发安全）。
func (s *Service) SetFeedHook(h FeedHook) {
	s.hookMu.Lock()
	s.hook = h
	s.hookMu.Unlock()
}

func (s *Service) feedHook() FeedHook {
	s.hookMu.RLock()
	h := s.hook
	s.hookMu.RUnlock()
	return h
}

// CreateInput 是管理端创建活动时的入参。
type CreateInput struct {
	Title         string         `json:"title"`
	Summary       string         `json:"summary"`
	Description   string         `json:"description"`
	Location      string         `json:"location"`
	StartsAt      time.Time      `json:"startsAt"`
	EndsAt        time.Time      `json:"endsAt"`
	TempSchema    []FieldSpec    `json:"tempSchema"`
	UniquePerUser bool           `json:"uniquePerUser"`
	Extra         map[string]any `json:"extra"`
}

// UpdateInput 是管理端局部更新活动时的入参（nil 字段保持原值）。
type UpdateInput struct {
	Title       *string        `json:"title"`
	Summary     *string        `json:"summary"`
	Description *string        `json:"description"`
	Location    *string        `json:"location"`
	StartsAt    *time.Time     `json:"startsAt"`
	EndsAt      *time.Time     `json:"endsAt"`
	Extra       map[string]any `json:"extra"`
}

// ListResult 是活动分页查询的结果。
type ListResult struct {
	Items []*Activity
	Next  *PageCursor
}

// Create 创建活动草稿；若声明了 tempSchema，则在拿到活动 ID 后自动动态建表并回写表名。
func (s *Service) Create(ctx context.Context, in CreateInput, actorID int64) (*Activity, error) {
	title := strings.TrimSpace(in.Title)
	if err := validateTitle(title); err != nil {
		return nil, err
	}
	if in.StartsAt.IsZero() || in.EndsAt.IsZero() || !in.EndsAt.After(in.StartsAt) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "活动结束时间必须晚于开始时间")
	}
	if err := ValidateTempSchema(in.TempSchema); err != nil {
		return nil, err
	}

	extra := in.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	a := &Activity{
		Title:         title,
		Summary:       strings.TrimSpace(in.Summary),
		Description:   in.Description,
		Location:      strings.TrimSpace(in.Location),
		StartsAt:      in.StartsAt.UTC(),
		EndsAt:        in.EndsAt.UTC(),
		Status:        StatusDraft,
		TempSchema:    cloneFieldSpecs(in.TempSchema),
		UniquePerUser: in.UniquePerUser,
		Extra:         extra,
		CreatedBy:     actorID,
	}
	if err := s.repo.Create(ctx, a); err != nil {
		return nil, err
	}

	if len(a.TempSchema) > 0 {
		tbl := TempTableName(a.ID)
		if err := s.repo.EnsureTempTable(ctx, tbl, a.TempSchema, a.UniquePerUser); err != nil {
			return nil, err
		}
		if err := s.repo.SetTempTable(ctx, a.ID, tbl); err != nil {
			return nil, err
		}
		a.TempTableName = tbl
	}
	return a, nil
}

// Update 更新活动的基础元数据（不修改已创建的动态表结构，避免线上破坏存量列）。
func (s *Service) Update(ctx context.Context, id int64, in UpdateInput) (*Activity, error) {
	a, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Title != nil {
		a.Title = strings.TrimSpace(*in.Title)
	}
	if in.Summary != nil {
		a.Summary = strings.TrimSpace(*in.Summary)
	}
	if in.Description != nil {
		a.Description = *in.Description
	}
	if in.Location != nil {
		a.Location = strings.TrimSpace(*in.Location)
	}
	if in.StartsAt != nil {
		a.StartsAt = in.StartsAt.UTC()
	}
	if in.EndsAt != nil {
		a.EndsAt = in.EndsAt.UTC()
	}
	if in.Extra != nil {
		a.Extra = in.Extra
	}

	if err := validateTitle(a.Title); err != nil {
		return nil, err
	}
	if a.StartsAt.IsZero() || a.EndsAt.IsZero() || !a.EndsAt.After(a.StartsAt) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "活动结束时间必须晚于开始时间")
	}

	if err := s.repo.Update(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// GetPublic 返回公开可见（已发布且未软删）的活动详情。
func (s *Service) GetPublic(ctx context.Context, id int64) (*Activity, error) {
	a, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.Status != StatusPublished {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return a, nil
}

// GetAdmin 返回管理端活动详情（草稿/已发布/已归档均可见）。
func (s *Service) GetAdmin(ctx context.Context, id int64) (*Activity, error) {
	return s.repo.FindByID(ctx, id)
}

// ListPublished 分页返回已发布活动列表（按 startsAt DESC, id DESC）。
func (s *Service) ListPublished(ctx context.Context, after PageCursor, limit int) (ListResult, error) {
	limit = clampLimit(limit, defaultLimit, maxLimit)
	items, err := s.repo.ListPublished(ctx, after, limit+1)
	if err != nil {
		return ListResult{}, err
	}
	var next *PageCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = &PageCursor{Time: last.StartsAt, ID: last.ID}
	}
	return ListResult{Items: items, Next: next}, nil
}

// ListAdmin 分页返回管理端活动列表（可选按状态过滤，按 createdAt DESC, id DESC）。
func (s *Service) ListAdmin(ctx context.Context, status Status, after PageCursor, limit int) (ListResult, error) {
	if status != "" && !ValidStatus(status) {
		return ListResult{}, apperr.Errorf(apperr.CodeValidationFailed, "非法的活动状态 %q", status)
	}
	limit = clampLimit(limit, defaultLimit, maxLimit)
	items, err := s.repo.ListAdmin(ctx, status, after, limit+1)
	if err != nil {
		return ListResult{}, err
	}
	var next *PageCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = &PageCursor{Time: last.CreatedAt, ID: last.ID}
	}
	return ListResult{Items: items, Next: next}, nil
}

// Publish 将活动置为已发布并记录发布时间，同时通知 FeedHook。
func (s *Service) Publish(ctx context.Context, id int64) (*Activity, error) {
	a, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now().UTC()
	if err := s.repo.SetStatus(ctx, id, StatusPublished, &now); err != nil {
		return nil, err
	}
	a.Status = StatusPublished
	a.PublishedAt = &now
	a.UpdatedAt = now

	if h := s.feedHook(); h != nil {
		h.ActivityPublished(ctx, FeedEvent{
			ID:       a.ID,
			Title:    a.Title,
			Summary:  a.Summary,
			CoverURL: a.CoverURL(),
			Location: a.Location,
			StartsAt: a.StartsAt,
			EndsAt:   a.EndsAt,
		})
	}
	return a, nil
}

// Unpublish 将活动下架归档，并通知 FeedHook 从信息流移除。
func (s *Service) Unpublish(ctx context.Context, id int64) (*Activity, error) {
	a, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.repo.SetStatus(ctx, id, StatusArchived, a.PublishedAt); err != nil {
		return nil, err
	}
	a.Status = StatusArchived
	a.UpdatedAt = s.clock.Now().UTC()

	if h := s.feedHook(); h != nil {
		h.ActivityRemoved(ctx, a.ID)
	}
	return a, nil
}

// Delete 软删活动、通知 FeedHook 移除，并在配置了临时表时 DROP TABLE 销毁物理临时表。
func (s *Service) Delete(ctx context.Context, id int64) error {
	a, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if err := s.repo.MarkDeleted(ctx, id, s.clock.Now().UTC()); err != nil {
		return err
	}
	if h := s.feedHook(); h != nil {
		h.ActivityRemoved(ctx, id)
	}
	if a.TempTableName != "" {
		if err := s.repo.DropTempTable(ctx, a.TempTableName); err != nil {
			return err
		}
	}
	return nil
}

// SubmitRecord 在活动有效期内向动态临时表写入一条用户提交记录。
func (s *Service) SubmitRecord(ctx context.Context, activityID int64, userID int64, data map[string]any) (*TempRecord, error) {
	if userID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "请先登录")
	}
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return nil, err
	}
	if a.Status != StatusPublished {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	now := s.clock.Now().UTC()
	if now.Before(a.StartsAt) || now.After(a.EndsAt) {
		return nil, apperr.Errorf(apperr.CodeForbidden, "活动不在开放提交时间窗内")
	}
	if a.TempTableName == "" {
		return nil, apperr.Errorf(apperr.CodeNotFound, "该活动未启用表单收集")
	}
	normalized, err := ValidateRecordPayload(a.TempSchema, data)
	if err != nil {
		return nil, err
	}
	return s.repo.InsertTempRecord(ctx, a.TempTableName, a.TempSchema, userID, normalized, now)
}

// MyRecords 查询当前用户在已发布活动下提交的记录。
func (s *Service) MyRecords(ctx context.Context, activityID int64, userID int64, limit int) ([]*TempRecord, error) {
	if userID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "请先登录")
	}
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return nil, err
	}
	if a.Status != StatusPublished {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	if a.TempTableName == "" {
		return nil, apperr.Errorf(apperr.CodeNotFound, "该活动未启用表单收集")
	}
	limit = clampLimit(limit, 50, maxRecLimit)
	return s.repo.ListTempRecordsByUser(ctx, a.TempTableName, a.TempSchema, userID, limit)
}

// RecordStats 返回已发布活动的公开提交统计。
func (s *Service) RecordStats(ctx context.Context, activityID int64) (RecordStats, error) {
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return RecordStats{}, err
	}
	if a.Status != StatusPublished {
		return RecordStats{}, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	if a.TempTableName == "" {
		return RecordStats{}, nil
	}
	return s.repo.TempRecordStats(ctx, a.TempTableName)
}

// AdminListRecords 管理端按 id DESC 分页查看活动临时表记录。
func (s *Service) AdminListRecords(ctx context.Context, activityID int64, afterID int64, limit int) ([]*TempRecord, int64, error) {
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return nil, 0, err
	}
	if a.TempTableName == "" {
		return nil, 0, apperr.Errorf(apperr.CodeNotFound, "该活动未启用表单收集")
	}
	limit = clampLimit(limit, 50, maxRecLimit)
	items, err := s.repo.ListTempRecords(ctx, a.TempTableName, a.TempSchema, afterID, limit+1)
	if err != nil {
		return nil, 0, err
	}
	var nextAfterID int64
	if len(items) > limit {
		items = items[:limit]
		nextAfterID = items[len(items)-1].ID
	}
	return items, nextAfterID, nil
}

// AdminClearRecords 管理端清空活动临时表中的所有记录（TRUNCATE RESTART IDENTITY）。
func (s *Service) AdminClearRecords(ctx context.Context, activityID int64) error {
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return err
	}
	if a.TempTableName == "" {
		return apperr.Errorf(apperr.CodeNotFound, "该活动未启用表单收集")
	}
	return s.repo.TruncateTempTable(ctx, a.TempTableName)
}

func validateTitle(title string) error {
	n := utf8.RuneCountInString(title)
	if n == 0 || n > maxTitleRunes {
		return apperr.Errorf(apperr.CodeValidationFailed, "活动标题长度需在 1~%d 个字符之间", maxTitleRunes)
	}
	return nil
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

func cloneFieldSpecs(src []FieldSpec) []FieldSpec {
	if len(src) == 0 {
		return nil
	}
	dst := make([]FieldSpec, len(src))
	copy(dst, src)
	return dst
}
