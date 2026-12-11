package activity

import (
	"context"
	"time"
)

// Repo 是农屿活动域的持久化抽象（含主表与动态物理临时表）。
//
// 实现位于 internal/content/activity/store/（内存版与 PostgreSQL 版），
// 领域层只面对本接口，不感知底层数据库驱动。
type Repo interface {
	// 主表 CRUD 与状态变更
	Create(ctx context.Context, a *Activity) error
	Update(ctx context.Context, a *Activity) error
	FindByID(ctx context.Context, id int64) (*Activity, error)
	ListPublished(ctx context.Context, after PageCursor, limit int) ([]*Activity, error)
	ListAdmin(ctx context.Context, status Status, after PageCursor, limit int) ([]*Activity, error)
	MarkDeleted(ctx context.Context, id int64, at time.Time) error
	SetCoverKey(ctx context.Context, id int64, key string) error
	SetDistPrefix(ctx context.Context, id int64, prefix string) error
	SetStatus(ctx context.Context, id int64, status Status, publishedAt *time.Time) error
	SetTempTable(ctx context.Context, id int64, tableName string) error

	// 动态物理临时表操作
	EnsureTempTable(ctx context.Context, tableName string, fields []FieldSpec, uniquePerUser bool) error
	InsertTempRecord(ctx context.Context, tableName string, fields []FieldSpec, userID int64, data map[string]any, now time.Time) (*TempRecord, error)
	ListTempRecordsByUser(ctx context.Context, tableName string, fields []FieldSpec, userID int64, limit int) ([]*TempRecord, error)
	ListTempRecords(ctx context.Context, tableName string, fields []FieldSpec, afterID int64, limit int) ([]*TempRecord, error)
	TempRecordStats(ctx context.Context, tableName string) (RecordStats, error)
	TruncateTempTable(ctx context.Context, tableName string) error
	DropTempTable(ctx context.Context, tableName string) error
}
