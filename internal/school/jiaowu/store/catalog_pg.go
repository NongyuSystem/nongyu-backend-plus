package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/school/jiaowu"
)

// CatalogPGRepo 是 jiaowu.CatalogRepo 的 PostgreSQL 实现。
type CatalogPGRepo struct {
	pool *pgxpool.Pool
}

// NewCatalogPGRepo 构造 PG 开课目录仓储。
func NewCatalogPGRepo(pool *pgxpool.Pool) *CatalogPGRepo {
	return &CatalogPGRepo{pool: pool}
}

const catalogColumns = `semester, category, course_code, course_number, department,
	course_id_with_name, course_name, course_type, classroom, schedule_time, week_range,
	credits, lecture_hours, lab_hours, practice_hours, total_hours, teacher,
	planned_count, selected_count, remaining_count, preferred_major, is_locked,
	campus, course_category, course_system, schedule_type, is_single_lab, synced_at`

// UpsertBatch 实现 jiaowu.CatalogRepo。
func (r *CatalogPGRepo) UpsertBatch(ctx context.Context, semester string, items []jiaowu.CatalogCourse, replaceSemester bool, now time.Time) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if replaceSemester {
		if _, err := tx.Exec(ctx, `DELETE FROM jiaowu_course_catalog WHERE semester = $1`, semester); err != nil {
			return 0, err
		}
	}

	if len(items) > 0 {
		batch := &pgx.Batch{}
		const sql = `
			INSERT INTO jiaowu_course_catalog (
				semester, category, course_code, course_number, department,
				course_id_with_name, course_name, course_type, classroom, schedule_time, week_range,
				credits, lecture_hours, lab_hours, practice_hours, total_hours, teacher,
				planned_count, selected_count, remaining_count, preferred_major, is_locked,
				campus, course_category, course_system, schedule_type, is_single_lab, synced_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28
			)
			ON CONFLICT (semester, course_code) DO UPDATE SET
				category = EXCLUDED.category,
				course_number = EXCLUDED.course_number,
				department = EXCLUDED.department,
				course_id_with_name = EXCLUDED.course_id_with_name,
				course_name = EXCLUDED.course_name,
				course_type = EXCLUDED.course_type,
				classroom = EXCLUDED.classroom,
				schedule_time = EXCLUDED.schedule_time,
				week_range = EXCLUDED.week_range,
				credits = EXCLUDED.credits,
				lecture_hours = EXCLUDED.lecture_hours,
				lab_hours = EXCLUDED.lab_hours,
				practice_hours = EXCLUDED.practice_hours,
				total_hours = EXCLUDED.total_hours,
				teacher = EXCLUDED.teacher,
				planned_count = EXCLUDED.planned_count,
				selected_count = EXCLUDED.selected_count,
				remaining_count = EXCLUDED.remaining_count,
				preferred_major = EXCLUDED.preferred_major,
				is_locked = EXCLUDED.is_locked,
				campus = EXCLUDED.campus,
				course_category = EXCLUDED.course_category,
				course_system = EXCLUDED.course_system,
				schedule_type = EXCLUDED.schedule_type,
				is_single_lab = EXCLUDED.is_single_lab,
				synced_at = EXCLUDED.synced_at`
		for _, it := range items {
			batch.Queue(sql,
				semester, it.Category, it.CourseCode, it.CourseNumber, it.Department,
				it.CourseIDWithName, it.CourseName, it.CourseType, it.Classroom, it.ScheduleTime, it.WeekRange,
				it.Credits, it.LectureHours, it.LabHours, it.PracticeHours, it.TotalHours, it.Teacher,
				it.PlannedCount, it.SelectedCount, it.RemainingCount, it.PreferredMajor, it.IsLocked,
				it.Campus, it.CourseCategory, it.CourseSystem, it.ScheduleType, it.IsSingleLab, now,
			)
		}
		br := tx.SendBatch(ctx, batch)
		for range items {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return 0, err
			}
		}
		if err := br.Close(); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(items), nil
}

// Query 实现 jiaowu.CatalogRepo。
func (r *CatalogPGRepo) Query(ctx context.Context, q jiaowu.CatalogQuery) (jiaowu.CatalogPage, error) {
	page := q.Page
	if page <= 0 {
		page = 1
	}
	limit := q.Limit
	if limit <= 0 {
		limit = jiaowu.DefaultCatalogLimit
	}
	sem := q.Semester
	if sem == "" {
		var err error
		sem, err = r.latestSemester(ctx)
		if err != nil {
			return jiaowu.CatalogPage{}, err
		}
	}
	out := jiaowu.CatalogPage{
		Semester: sem,
		Page:     page,
		Limit:    limit,
		Items:    []jiaowu.CatalogCourse{},
	}
	if sem == "" {
		return out, nil
	}

	var (
		clauses = []string{"semester = $1"}
		args    = []any{sem}
	)
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if q.Campus != "" {
		clauses = append(clauses, "campus = "+addArg(q.Campus))
	}
	if q.Category != "" {
		clauses = append(clauses, "category = "+addArg(q.Category))
	}
	if q.CourseType != "" {
		clauses = append(clauses, "course_type = "+addArg(q.CourseType))
	}
	if q.OnlyAvailable {
		clauses = append(clauses, "remaining_count > 0")
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		ph := addArg("%" + escapeLike(kw) + "%")
		clauses = append(clauses, fmt.Sprintf(
			"(course_name ILIKE %s ESCAPE '\\' OR teacher ILIKE %s ESCAPE '\\' OR course_code ILIKE %s ESCAPE '\\' OR department ILIKE %s ESCAPE '\\')",
			ph, ph, ph, ph,
		))
	}
	where := strings.Join(clauses, " AND ")

	var (
		total    int
		syncedAt *time.Time
	)
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*), MAX(synced_at) FROM jiaowu_course_catalog WHERE `+where, args...).Scan(&total, &syncedAt); err != nil {
		return jiaowu.CatalogPage{}, err
	}
	out.Total = total
	if syncedAt != nil {
		out.SyncedAt = syncedAt.UTC().Format(time.RFC3339)
	}
	if total == 0 {
		return out, nil
	}

	offset := (page - 1) * limit
	limitPH := addArg(limit)
	offsetPH := addArg(offset)
	rows, err := r.pool.Query(ctx, `SELECT `+catalogColumns+`
		FROM jiaowu_course_catalog
		WHERE `+where+`
		ORDER BY course_code ASC
		LIMIT `+limitPH+` OFFSET `+offsetPH, args...)
	if err != nil {
		return jiaowu.CatalogPage{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var it jiaowu.CatalogCourse
		if err := rows.Scan(
			&it.Semester, &it.Category, &it.CourseCode, &it.CourseNumber, &it.Department,
			&it.CourseIDWithName, &it.CourseName, &it.CourseType, &it.Classroom, &it.ScheduleTime, &it.WeekRange,
			&it.Credits, &it.LectureHours, &it.LabHours, &it.PracticeHours, &it.TotalHours, &it.Teacher,
			&it.PlannedCount, &it.SelectedCount, &it.RemainingCount, &it.PreferredMajor, &it.IsLocked,
			&it.Campus, &it.CourseCategory, &it.CourseSystem, &it.ScheduleType, &it.IsSingleLab, &it.SyncedAt,
		); err != nil {
			return jiaowu.CatalogPage{}, err
		}
		out.Items = append(out.Items, it)
	}
	return out, rows.Err()
}

// Meta 实现 jiaowu.CatalogRepo。
func (r *CatalogPGRepo) Meta(ctx context.Context, semester string) (jiaowu.CatalogMeta, error) {
	sems, err := r.distinctStrings(ctx, `SELECT DISTINCT semester FROM jiaowu_course_catalog ORDER BY semester DESC`)
	if err != nil {
		return jiaowu.CatalogMeta{}, err
	}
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
	if sem == "" {
		return meta, nil
	}
	var syncedAt *time.Time
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*), MAX(synced_at) FROM jiaowu_course_catalog WHERE semester = $1`, sem).Scan(&meta.Total, &syncedAt); err != nil {
		return jiaowu.CatalogMeta{}, err
	}
	if syncedAt != nil {
		meta.SyncedAt = syncedAt.UTC().Format(time.RFC3339)
	}
	if meta.Campuses, err = r.distinctStrings(ctx, `SELECT DISTINCT campus FROM jiaowu_course_catalog WHERE semester = $1 AND campus <> '' ORDER BY campus`, sem); err != nil {
		return jiaowu.CatalogMeta{}, err
	}
	if meta.Categories, err = r.distinctStrings(ctx, `SELECT DISTINCT category FROM jiaowu_course_catalog WHERE semester = $1 AND category <> '' ORDER BY category`, sem); err != nil {
		return jiaowu.CatalogMeta{}, err
	}
	if meta.CourseTypes, err = r.distinctStrings(ctx, `SELECT DISTINCT course_type FROM jiaowu_course_catalog WHERE semester = $1 AND course_type <> '' ORDER BY course_type`, sem); err != nil {
		return jiaowu.CatalogMeta{}, err
	}
	return meta, nil
}

func (r *CatalogPGRepo) latestSemester(ctx context.Context) (string, error) {
	var sem string
	err := r.pool.QueryRow(ctx, `SELECT semester FROM jiaowu_course_catalog ORDER BY semester DESC LIMIT 1`).Scan(&sem)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return sem, err
}

func (r *CatalogPGRepo) distinctStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
