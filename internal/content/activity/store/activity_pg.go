package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/platform/pg"
)

// ActivityPGRepo 是 activity.Repo 的 PostgreSQL 实现。
//
// 除主表 activities 的常规 CRUD 外，还承载每个活动的动态物理临时表
// （act_tmp_<id>）全生命周期：CREATE TABLE / INSERT / SELECT / STATS / TRUNCATE / DROP TABLE。
// 所有动态 SQL 在执行前均强制二次校验表名与字段白名单，并使用双引号包裹标识符，
// 字段值一律走参数占位符（$1, $2...），彻底杜绝 SQL 注入。
type ActivityPGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// NewActivityPGRepo 构造 PostgreSQL 活动仓储；now 为 nil 时默认 time.Now。
func NewActivityPGRepo(pool *pgxpool.Pool, now func() time.Time) *ActivityPGRepo {
	if now == nil {
		now = time.Now
	}
	return &ActivityPGRepo{pool: pool, nowFn: now}
}

const activityColumns = `id, title, summary, description, location, starts_at, ends_at,
	cover_object_key, dist_prefix, status, temp_table_name, temp_schema,
	unique_per_user, extra, published_at, created_by, created_at, updated_at, deleted_at`

func (r *ActivityPGRepo) Create(ctx context.Context, a *activity.Activity) error {
	now := r.nowFn().UTC()
	schemaJSON, err := marshalTempSchema(a.TempSchema)
	if err != nil {
		return err
	}
	extraJSON, err := marshalExtra(a.Extra)
	if err != nil {
		return err
	}
	return r.pool.QueryRow(ctx, `
		INSERT INTO activities (
			title, summary, description, location, starts_at, ends_at,
			cover_object_key, dist_prefix, status, temp_table_name, temp_schema,
			unique_per_user, extra, published_at, created_by, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$16)
		RETURNING id, created_at, updated_at`,
		a.Title, a.Summary, a.Description, a.Location, a.StartsAt, a.EndsAt,
		a.CoverObjectKey, a.DistPrefix, string(a.Status), a.TempTableName, schemaJSON,
		a.UniquePerUser, extraJSON, pg.TimePtrToPG(a.PublishedAt), a.CreatedBy, now,
	).Scan(&a.ID, &a.CreatedAt, &a.UpdatedAt)
}

func (r *ActivityPGRepo) Update(ctx context.Context, a *activity.Activity) error {
	now := r.nowFn().UTC()
	extraJSON, err := marshalExtra(a.Extra)
	if err != nil {
		return err
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET
			title = $2, summary = $3, description = $4, location = $5,
			starts_at = $6, ends_at = $7, extra = $8, updated_at = $9
		 WHERE id = $1 AND deleted_at IS NULL`,
		a.ID, a.Title, a.Summary, a.Description, a.Location,
		a.StartsAt, a.EndsAt, extraJSON, now,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	a.UpdatedAt = now
	return nil
}

func (r *ActivityPGRepo) FindByID(ctx context.Context, id int64) (*activity.Activity, error) {
	row := r.pool.QueryRow(ctx,
		`SELECT `+activityColumns+` FROM activities WHERE id = $1 AND deleted_at IS NULL`, id)
	a, err := scanActivity(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *ActivityPGRepo) ListPublished(ctx context.Context, after activity.PageCursor, limit int) ([]*activity.Activity, error) {
	b := &pg.Args{}
	sql := `SELECT ` + activityColumns + ` FROM activities WHERE deleted_at IS NULL AND status = 'published'`
	if !after.Zero() {
		sql += ` AND (starts_at, id) < (` + b.Add(after.Time) + `, ` + b.Add(after.ID) + `)`
	}
	sql += ` ORDER BY starts_at DESC, id DESC`
	if limit > 0 {
		sql += ` LIMIT ` + b.Add(limit)
	}
	return r.queryActivities(ctx, sql, b.All()...)
}

func (r *ActivityPGRepo) ListAdmin(ctx context.Context, status activity.Status, after activity.PageCursor, limit int) ([]*activity.Activity, error) {
	b := &pg.Args{}
	sql := `SELECT ` + activityColumns + ` FROM activities WHERE deleted_at IS NULL`
	if status != "" {
		sql += ` AND status = ` + b.Add(string(status))
	}
	if !after.Zero() {
		sql += ` AND (created_at, id) < (` + b.Add(after.Time) + `, ` + b.Add(after.ID) + `)`
	}
	sql += ` ORDER BY created_at DESC, id DESC`
	if limit > 0 {
		sql += ` LIMIT ` + b.Add(limit)
	}
	return r.queryActivities(ctx, sql, b.All()...)
}

func (r *ActivityPGRepo) MarkDeleted(ctx context.Context, id int64, at time.Time) error {
	ts := at.UTC()
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET deleted_at = $2, updated_at = $2
		 WHERE id = $1 AND deleted_at IS NULL`, id, ts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var exists bool
	err = r.pool.QueryRow(ctx, `SELECT true FROM activities WHERE id = $1`, id).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return err
}

func (r *ActivityPGRepo) SetCoverKey(ctx context.Context, id int64, key string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET cover_object_key = $2, updated_at = $3
		 WHERE id = $1 AND deleted_at IS NULL`, id, key, r.nowFn().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return nil
}

func (r *ActivityPGRepo) SetDistPrefix(ctx context.Context, id int64, prefix string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET dist_prefix = $2, updated_at = $3
		 WHERE id = $1 AND deleted_at IS NULL`, id, prefix, r.nowFn().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return nil
}

func (r *ActivityPGRepo) SetStatus(ctx context.Context, id int64, status activity.Status, publishedAt *time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET status = $2, published_at = $3, updated_at = $4
		 WHERE id = $1 AND deleted_at IS NULL`,
		id, string(status), pg.TimePtrToPG(publishedAt), r.nowFn().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return nil
}

func (r *ActivityPGRepo) SetTempTable(ctx context.Context, id int64, tableName string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE activities SET temp_table_name = $2, updated_at = $3
		 WHERE id = $1 AND deleted_at IS NULL`, id, tableName, r.nowFn().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "活动不存在")
	}
	return nil
}

// ---------- 动态物理临时表操作 ----------

func (r *ActivityPGRepo) EnsureTempTable(ctx context.Context, tableName string, fields []activity.FieldSpec, uniquePerUser bool) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return err
	}

	cols := make([]string, 0, len(fields)+5)
	cols = append(cols, "id BIGSERIAL PRIMARY KEY", "user_id BIGINT NOT NULL")
	for _, f := range fields {
		sqlType, ok := activity.SQLColumnType(f.Type)
		if !ok {
			return apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 类型非法", f.Name)
		}
		cols = append(cols, fmt.Sprintf("%s %s", quoteIdent(f.Name), sqlType))
	}
	cols = append(cols,
		"created_at TIMESTAMPTZ NOT NULL DEFAULT now()",
		"updated_at TIMESTAMPTZ NOT NULL DEFAULT now()",
	)
	if uniquePerUser {
		cols = append(cols, "UNIQUE (user_id)")
	}

	ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s)", quoteIdent(tableName), strings.Join(cols, ", "))
	if _, err := r.pool.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("activity: 创建动态临时表 %s 失败: %w", tableName, err)
	}

	if !uniquePerUser {
		idxName := "idx_" + tableName + "_user"
		idxDDL := fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (user_id)", quoteIdent(idxName), quoteIdent(tableName))
		if _, err := r.pool.Exec(ctx, idxDDL); err != nil {
			return fmt.Errorf("activity: 创建临时表索引 %s 失败: %w", idxName, err)
		}
	}
	return nil
}

func (r *ActivityPGRepo) InsertTempRecord(ctx context.Context, tableName string, fields []activity.FieldSpec, userID int64, data map[string]any, now time.Time) (*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	b := &pg.Args{}
	colNames := make([]string, 0, len(fields)+3)
	placeholders := make([]string, 0, len(fields)+3)

	colNames = append(colNames, "user_id")
	placeholders = append(placeholders, b.Add(userID))

	for _, f := range fields {
		colNames = append(colNames, quoteIdent(f.Name))
		val, exists := data[f.Name]
		if !exists || val == nil {
			placeholders = append(placeholders, b.Add(nil))
			continue
		}
		if f.Type == activity.FieldJSON {
			raw, err := json.Marshal(val)
			if err != nil {
				return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q JSON 序列化失败", f.Name)
			}
			placeholders = append(placeholders, b.Add(string(raw)))
		} else {
			placeholders = append(placeholders, b.Add(val))
		}
	}

	ts := now.UTC()
	tsPH := b.Add(ts)
	colNames = append(colNames, "created_at", "updated_at")
	placeholders = append(placeholders, tsPH, tsPH)

	sql := fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s) RETURNING id, created_at, updated_at",
		quoteIdent(tableName),
		strings.Join(colNames, ", "),
		strings.Join(placeholders, ", "),
	)

	rec := &activity.TempRecord{
		UserID: userID,
		Data:   cloneMap(data),
	}
	err := r.pool.QueryRow(ctx, sql, b.All()...).Scan(&rec.ID, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, apperr.Errorf(apperr.CodeConflict, "您已提交过该活动表单，不能重复提交")
		}
		return nil, fmt.Errorf("activity: 写入临时表 %s 失败: %w", tableName, err)
	}
	return rec, nil
}

func (r *ActivityPGRepo) ListTempRecordsByUser(ctx context.Context, tableName string, fields []activity.FieldSpec, userID int64, limit int) ([]*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	b := &pg.Args{}
	sql := fmt.Sprintf("SELECT %s FROM %s WHERE user_id = %s ORDER BY id DESC",
		tempSelectColumns(fields), quoteIdent(tableName), b.Add(userID))
	if limit > 0 {
		sql += " LIMIT " + b.Add(limit)
	}
	return r.queryTempRecords(ctx, fields, sql, b.All()...)
}

func (r *ActivityPGRepo) ListTempRecords(ctx context.Context, tableName string, fields []activity.FieldSpec, afterID int64, limit int) ([]*activity.TempRecord, error) {
	if !activity.ValidTempTableName(tableName) {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	if err := activity.ValidateTempSchema(fields); err != nil {
		return nil, err
	}

	b := &pg.Args{}
	sql := fmt.Sprintf("SELECT %s FROM %s", tempSelectColumns(fields), quoteIdent(tableName))
	if afterID > 0 {
		sql += " WHERE id < " + b.Add(afterID)
	}
	sql += " ORDER BY id DESC"
	if limit > 0 {
		sql += " LIMIT " + b.Add(limit)
	}
	return r.queryTempRecords(ctx, fields, sql, b.All()...)
}

func (r *ActivityPGRepo) TempRecordStats(ctx context.Context, tableName string) (activity.RecordStats, error) {
	if !activity.ValidTempTableName(tableName) {
		return activity.RecordStats{}, apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	var st activity.RecordStats
	sql := fmt.Sprintf("SELECT COUNT(*), COUNT(DISTINCT user_id) FROM %s", quoteIdent(tableName))
	if err := r.pool.QueryRow(ctx, sql).Scan(&st.Total, &st.UniqueUsers); err != nil {
		return activity.RecordStats{}, fmt.Errorf("activity: 统计临时表 %s 失败: %w", tableName, err)
	}
	return st, nil
}

func (r *ActivityPGRepo) TruncateTempTable(ctx context.Context, tableName string) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	sql := fmt.Sprintf("TRUNCATE TABLE %s RESTART IDENTITY", quoteIdent(tableName))
	if _, err := r.pool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("activity: 清空临时表 %s 失败: %w", tableName, err)
	}
	return nil
}

func (r *ActivityPGRepo) DropTempTable(ctx context.Context, tableName string) error {
	if !activity.ValidTempTableName(tableName) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法临时表名 %q", tableName)
	}
	sql := fmt.Sprintf("DROP TABLE IF EXISTS %s", quoteIdent(tableName))
	if _, err := r.pool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("activity: 删除临时表 %s 失败: %w", tableName, err)
	}
	return nil
}

// ---------- 扫描与序列化辅助 ----------

func (r *ActivityPGRepo) queryActivities(ctx context.Context, sql string, args ...any) ([]*activity.Activity, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*activity.Activity, 0, 16)
	for rows.Next() {
		a, err := scanActivity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func scanActivity(row pg.RowScanner) (*activity.Activity, error) {
	var (
		a         activity.Activity
		status    string
		schemaRaw []byte
		extraRaw  []byte
		published pgtype.Timestamptz
		deleted   pgtype.Timestamptz
	)
	err := row.Scan(
		&a.ID, &a.Title, &a.Summary, &a.Description, &a.Location, &a.StartsAt, &a.EndsAt,
		&a.CoverObjectKey, &a.DistPrefix, &status, &a.TempTableName, &schemaRaw,
		&a.UniquePerUser, &extraRaw, &published, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &deleted,
	)
	if err != nil {
		return nil, err
	}
	a.Status = activity.Status(status)
	a.PublishedAt = pg.TimePtr(published)
	a.DeletedAt = pg.TimePtr(deleted)
	if len(schemaRaw) > 0 {
		var fs []activity.FieldSpec
		if err := json.Unmarshal(schemaRaw, &fs); err != nil {
			return nil, fmt.Errorf("activity: 解析 temp_schema 失败: %w", err)
		}
		if len(fs) > 0 {
			a.TempSchema = fs
		}
	}
	if len(extraRaw) > 0 {
		var ex map[string]any
		if err := json.Unmarshal(extraRaw, &ex); err != nil {
			return nil, fmt.Errorf("activity: 解析 extra 失败: %w", err)
		}
		a.Extra = ex
	}
	return &a, nil
}

func (r *ActivityPGRepo) queryTempRecords(ctx context.Context, fields []activity.FieldSpec, sql string, args ...any) ([]*activity.TempRecord, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*activity.TempRecord, 0, 16)
	for rows.Next() {
		rec, err := scanTempRecord(rows, fields)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func tempSelectColumns(fields []activity.FieldSpec) string {
	cols := make([]string, 0, len(fields)+4)
	cols = append(cols, "id", "user_id")
	for _, f := range fields {
		cols = append(cols, quoteIdent(f.Name))
	}
	cols = append(cols, "created_at", "updated_at")
	return strings.Join(cols, ", ")
}

func scanTempRecord(row pg.RowScanner, fields []activity.FieldSpec) (*activity.TempRecord, error) {
	rec := &activity.TempRecord{
		Data: make(map[string]any, len(fields)),
	}
	holders := make([]any, len(fields))
	dests := make([]any, 0, len(fields)+4)
	dests = append(dests, &rec.ID, &rec.UserID)

	for i, f := range fields {
		switch f.Type {
		case activity.FieldText:
			var v pgtype.Text
			holders[i] = &v
		case activity.FieldInt:
			var v pgtype.Int8
			holders[i] = &v
		case activity.FieldFloat:
			var v pgtype.Float8
			holders[i] = &v
		case activity.FieldBool:
			var v pgtype.Bool
			holders[i] = &v
		case activity.FieldJSON:
			var v []byte
			holders[i] = &v
		case activity.FieldTimestamp:
			var v pgtype.Timestamptz
			holders[i] = &v
		default:
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "不支持的字段类型 %q", f.Type)
		}
		dests = append(dests, holders[i])
	}
	dests = append(dests, &rec.CreatedAt, &rec.UpdatedAt)

	if err := row.Scan(dests...); err != nil {
		return nil, err
	}

	for i, f := range fields {
		switch f.Type {
		case activity.FieldText:
			v := holders[i].(*pgtype.Text)
			if v.Valid {
				rec.Data[f.Name] = v.String
			}
		case activity.FieldInt:
			v := holders[i].(*pgtype.Int8)
			if v.Valid {
				rec.Data[f.Name] = v.Int64
			}
		case activity.FieldFloat:
			v := holders[i].(*pgtype.Float8)
			if v.Valid {
				rec.Data[f.Name] = v.Float64
			}
		case activity.FieldBool:
			v := holders[i].(*pgtype.Bool)
			if v.Valid {
				rec.Data[f.Name] = v.Bool
			}
		case activity.FieldJSON:
			v := *(holders[i].(*[]byte))
			if len(v) > 0 {
				var parsed any
				if err := json.Unmarshal(v, &parsed); err != nil {
					return nil, fmt.Errorf("activity: 解析临时表 JSON 列 %s 失败: %w", f.Name, err)
				}
				rec.Data[f.Name] = parsed
			}
		case activity.FieldTimestamp:
			v := holders[i].(*pgtype.Timestamptz)
			if v.Valid {
				rec.Data[f.Name] = v.Time.UTC()
			}
		}
	}
	return rec, nil
}

func marshalTempSchema(fields []activity.FieldSpec) (string, error) {
	if len(fields) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("activity: 序列化 temp_schema 失败: %w", err)
	}
	return string(b), nil
}

func marshalExtra(extra map[string]any) (string, error) {
	if len(extra) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(extra)
	if err != nil {
		return "", fmt.Errorf("activity: 序列化 extra 失败: %w", err)
	}
	return string(b), nil
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// 编译期确认：PG 实现满足领域接口。
var _ activity.Repo = (*ActivityPGRepo)(nil)
