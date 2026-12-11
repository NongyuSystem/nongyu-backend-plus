// Package activity 实现「农屿活动」业务域。
//
// 每个活动包含：
//   - 基础元数据（时间窗、地点、封面、状态等），存于主表 activities；
//   - 独立前端静态产物（dist 压缩包解压至 ObjectStore），经后端流式代理托管；
//   - 可选的动态物理临时表（act_tmp_<id>），按严格白名单 schema 动态建表，
//     承载活动期间的用户表单/报名提交，活动删除时整表 DROP 清理。
//
// 架构约束：本包仅依赖标准库、internal/apperr、internal/pagination、
// internal/platform 与 github.com/gin-gonic/gin，不 import server / app /
// identity / feed / pgx 或其它业务域。
package activity

import (
	"fmt"
	"time"
)

// Status 是活动的生命周期状态闭集，与 migrations/0028_activities.sql 的 CHECK 对齐。
type Status string

const (
	StatusDraft     Status = "draft"
	StatusPublished Status = "published"
	StatusArchived  Status = "archived"
)

// ValidStatus 判断状态是否在闭集内。
func ValidStatus(s Status) bool {
	switch s {
	case StatusDraft, StatusPublished, StatusArchived:
		return true
	default:
		return false
	}
}

// Activity 是「农屿活动」主实体，与 migrations/0028_activities.sql 一一对应。
type Activity struct {
	ID             int64          `json:"id"`
	Title          string         `json:"title"`
	Summary        string         `json:"summary"`
	Description    string         `json:"description"`
	Location       string         `json:"location"`
	StartsAt       time.Time      `json:"startsAt"`
	EndsAt         time.Time      `json:"endsAt"`
	CoverObjectKey string         `json:"coverObjectKey,omitempty"`
	DistPrefix     string         `json:"distPrefix,omitempty"`
	Status         Status         `json:"status"`
	TempTableName  string         `json:"tempTableName,omitempty"`
	TempSchema     []FieldSpec    `json:"tempSchema,omitempty"`
	UniquePerUser  bool           `json:"uniquePerUser"`
	Extra          map[string]any `json:"extra,omitempty"`
	PublishedAt    *time.Time     `json:"publishedAt,omitempty"`
	CreatedBy      int64          `json:"createdBy"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
	DeletedAt      *time.Time     `json:"deletedAt,omitempty"`
}

// CoverURL 返回活动的对外封面路径；未上传封面时返回空串。
func (a *Activity) CoverURL() string {
	if a == nil || a.ID <= 0 || a.CoverObjectKey == "" {
		return ""
	}
	return fmt.Sprintf("/activities/%d/cover", a.ID)
}

// PageURL 返回活动独立前端页面的入口路径；未上传 dist 时返回空串。
func (a *Activity) PageURL() string {
	if a == nil || a.ID <= 0 || a.DistPrefix == "" {
		return ""
	}
	return fmt.Sprintf("/activities/%d/page/", a.ID)
}

// TempRecord 是动态物理临时表中的一条用户提交记录。
type TempRecord struct {
	ID        int64          `json:"id"`
	UserID    int64          `json:"userId"`
	Data      map[string]any `json:"data"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
}

// RecordStats 是活动临时表的聚合统计。
type RecordStats struct {
	Total       int64 `json:"total"`
	UniqueUsers int64 `json:"uniqueUsers"`
}

// PageCursor 是活动列表的分页游标（公开列表按 startsAt+id，管理端按 createdAt+id）。
type PageCursor struct {
	Time time.Time
	ID   int64
}

// Zero 判断游标是否为零值（表示从第一页开始）。
func (c PageCursor) Zero() bool {
	return c.ID == 0 && c.Time.IsZero()
}

// LessForPublished 定义公开列表的领域排序：starts_at DESC, id DESC。
//
// 与 migrations/0028_activities.sql 的 idx_activities_published 索引顺序对齐，
// 让内存实现、PG 实现与测试共享同一份排序真源。
func LessForPublished(a, b *Activity) bool {
	if !a.StartsAt.Equal(b.StartsAt) {
		return a.StartsAt.After(b.StartsAt)
	}
	return a.ID > b.ID
}

// LessForAdmin 定义管理端列表的领域排序：created_at DESC, id DESC。
//
// 与 migrations/0028_activities.sql 的 idx_activities_admin 索引顺序对齐。
func LessForAdmin(a, b *Activity) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}
