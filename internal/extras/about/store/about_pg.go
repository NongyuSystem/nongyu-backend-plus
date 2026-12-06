package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/extras/about"
)

// AboutPGRepo 是 about.Repo 的 **PostgreSQL 实现**。
//
// 与 AboutMemoryRepo 是同一领域接口的两个实现，排序口径必须逐条对齐：
//   - 历史：(major_sort DESC, major_title ASC, version_code DESC, sort_order DESC)
//   - 荣誉：(sort_order ASC, id ASC)
//   - 人员：(分组权重 ASC, sort_order ASC, id ASC) —— 分组权重由 SQL 里的
//     CASE 表达（IOT 工作室 = 0，其余 = 1），与 about.GroupOrder 同一口径
//   - 条款：(必需在前 ASC, sort_order ASC, key ASC)
//
// 表结构见 migrations/0014_about.sql。列清单写死而非 SELECT *：
// 迁移只增不改，SELECT * 会在加列时让 Scan 参数错位，报错点在运行时且难定位。
type AboutPGRepo struct {
	pool *pgxpool.Pool
}

// NewAboutPGRepo 构造 PG 仓储。pool 不得为 nil（装配层只在配了 DATABASE_URL 时构造）。
func NewAboutPGRepo(pool *pgxpool.Pool) *AboutPGRepo {
	return &AboutPGRepo{pool: pool}
}

// ---------- 版本历史 ----------

const historyColumns = `id, major_title, major_sort, summary, version_code,
	version_name, title, notes, released_at, sort_order`

// CreateHistoryItem 实现 about.Repo。
func (r *AboutPGRepo) CreateHistoryItem(ctx context.Context, rec *about.HistoryRecord) error {
	notes := rec.Notes
	if notes == nil {
		notes = []string{}
	}
	err := r.pool.QueryRow(ctx, `
		INSERT INTO about_history (
			major_title, major_sort, summary, version_code, version_name,
			title, notes, released_at, sort_order
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		RETURNING id`,
		rec.MajorTitle, rec.MajorSort, rec.Summary, rec.VersionCode, rec.VersionName,
		rec.Title, notes, rec.ReleasedAt, rec.SortOrder,
	).Scan(&rec.ID)
	if err != nil {
		return fmt.Errorf("about: 写入版本历史失败：%w", err)
	}
	return nil
}

// UpdateHistoryItem 实现 about.Repo。
func (r *AboutPGRepo) UpdateHistoryItem(ctx context.Context, rec *about.HistoryRecord) error {
	notes := rec.Notes
	if notes == nil {
		notes = []string{}
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE about_history SET
			major_title=$2, major_sort=$3, summary=$4, version_code=$5,
			version_name=$6, title=$7, notes=$8, released_at=$9, sort_order=$10
		 WHERE id=$1`,
		rec.ID, rec.MajorTitle, rec.MajorSort, rec.Summary, rec.VersionCode,
		rec.VersionName, rec.Title, notes, rec.ReleasedAt, rec.SortOrder,
	)
	if err != nil {
		return fmt.Errorf("about: 更新版本历史失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// DeleteHistoryItem 实现 about.Repo。
func (r *AboutPGRepo) DeleteHistoryItem(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM about_history WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// HistoryItems 实现 about.Repo。
func (r *AboutPGRepo) HistoryItems(ctx context.Context) ([]about.HistoryRecord, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+historyColumns+`
		FROM about_history
		ORDER BY major_sort DESC, major_title ASC, version_code DESC, sort_order DESC`)
	if err != nil {
		return nil, fmt.Errorf("about: 查询版本历史失败：%w", err)
	}
	defer rows.Close()

	out := make([]about.HistoryRecord, 0, 16)
	for rows.Next() {
		var rec about.HistoryRecord
		if err := rows.Scan(
			&rec.ID, &rec.MajorTitle, &rec.MajorSort, &rec.Summary, &rec.VersionCode,
			&rec.VersionName, &rec.Title, &rec.Notes, &rec.ReleasedAt, &rec.SortOrder,
		); err != nil {
			return nil, fmt.Errorf("about: 扫描版本历史失败：%w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("about: 遍历版本历史失败：%w", err)
	}
	return out, nil
}

// ---------- 荣誉 ----------

// CreateHonor 实现 about.Repo。
func (r *AboutPGRepo) CreateHonor(ctx context.Context, h *about.Honor) error {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO about_honors (
			title, issuer, level, received_on, description, icon_url, sort_order
		) VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id`,
		h.Title, h.Issuer, h.Level, h.Date, h.Description, h.IconURL, h.SortOrder,
	).Scan(&h.ID)
	if err != nil {
		return fmt.Errorf("about: 写入荣誉失败：%w", err)
	}
	return nil
}

// UpdateHonor 实现 about.Repo。
func (r *AboutPGRepo) UpdateHonor(ctx context.Context, h *about.Honor) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE about_honors SET
			title=$2, issuer=$3, level=$4, received_on=$5,
			description=$6, icon_url=$7, sort_order=$8
		 WHERE id=$1`,
		h.ID, h.Title, h.Issuer, h.Level, h.Date, h.Description, h.IconURL, h.SortOrder,
	)
	if err != nil {
		return fmt.Errorf("about: 更新荣誉失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// DeleteHonor 实现 about.Repo。
func (r *AboutPGRepo) DeleteHonor(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM about_honors WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// Honors 实现 about.Repo。
func (r *AboutPGRepo) Honors(ctx context.Context) ([]about.Honor, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, title, issuer, level, received_on, description, icon_url, sort_order
		FROM about_honors
		ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("about: 查询荣誉失败：%w", err)
	}
	defer rows.Close()

	out := make([]about.Honor, 0, 16)
	for rows.Next() {
		var h about.Honor
		if err := rows.Scan(&h.ID, &h.Title, &h.Issuer, &h.Level, &h.Date,
			&h.Description, &h.IconURL, &h.SortOrder); err != nil {
			return nil, fmt.Errorf("about: 扫描荣誉失败：%w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("about: 遍历荣誉失败：%w", err)
	}
	return out, nil
}

// ---------- 开发人员 ----------

// CreateContributor 实现 about.Repo。
func (r *AboutPGRepo) CreateContributor(ctx context.Context, p *about.Contributor) error {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO about_contributors (
			group_name, avatar_url, name, role, contribution, sort_order
		) VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING id`,
		p.Group, p.AvatarURL, p.Name, p.Role, p.Contribution, p.SortOrder,
	).Scan(&p.ID)
	if err != nil {
		return fmt.Errorf("about: 写入开发人员失败：%w", err)
	}
	return nil
}

// UpdateContributor 实现 about.Repo。
func (r *AboutPGRepo) UpdateContributor(ctx context.Context, p *about.Contributor) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE about_contributors SET
			group_name=$2, avatar_url=$3, name=$4, role=$5, contribution=$6, sort_order=$7
		 WHERE id=$1`,
		p.ID, p.Group, p.AvatarURL, p.Name, p.Role, p.Contribution, p.SortOrder,
	)
	if err != nil {
		return fmt.Errorf("about: 更新人员失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// DeleteContributor 实现 about.Repo。
func (r *AboutPGRepo) DeleteContributor(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM about_contributors WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return about.ErrNotFound
	}
	return nil
}

// Contributors 实现 about.Repo。
//
// 分组权重用 CASE 表达而不是另建分组表：分组只有两个固定值（契约常量），
// 建表只会多一次 join 与一处「分组表里多了一行没人认识的分组」的风险。
func (r *AboutPGRepo) Contributors(ctx context.Context) ([]about.Contributor, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, group_name, avatar_url, name, role, contribution, sort_order
		FROM about_contributors
		ORDER BY CASE WHEN group_name = $1 THEN 0 ELSE 1 END ASC,
		         sort_order ASC, id ASC`, about.ContributorGroupIOT)
	if err != nil {
		return nil, fmt.Errorf("about: 查询开发人员失败：%w", err)
	}
	defer rows.Close()

	out := make([]about.Contributor, 0, 16)
	for rows.Next() {
		var p about.Contributor
		if err := rows.Scan(&p.ID, &p.Group, &p.AvatarURL, &p.Name, &p.Role,
			&p.Contribution, &p.SortOrder); err != nil {
			return nil, fmt.Errorf("about: 扫描开发人员失败：%w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("about: 遍历开发人员失败：%w", err)
	}
	return out, nil
}

// ---------- 协议条款 ----------

// UpsertAgreement 实现 about.Repo：按 key 覆盖，不新增行。
func (r *AboutPGRepo) UpsertAgreement(ctx context.Context, a *about.Agreement) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO about_agreements (key, title, kind, content, version)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (key) DO UPDATE SET
			title = EXCLUDED.title,
			kind = EXCLUDED.kind,
			content = EXCLUDED.content,
			version = EXCLUDED.version,
			updated_at = now()`,
		a.Key, a.Title, a.Kind, a.Content, a.Version)
	if err != nil {
		return fmt.Errorf("about: 写入协议条款失败：%w", err)
	}
	return nil
}

// Agreements 实现 about.Repo。
func (r *AboutPGRepo) Agreements(ctx context.Context) ([]about.Agreement, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT key, title, kind, content, version
		FROM about_agreements
		ORDER BY CASE WHEN kind = $1 THEN 0 ELSE 1 END ASC, key ASC`,
		about.AgreementKindRequired)
	if err != nil {
		return nil, fmt.Errorf("about: 查询协议条款失败：%w", err)
	}
	defer rows.Close()

	out := make([]about.Agreement, 0, 8)
	for rows.Next() {
		var a about.Agreement
		if err := rows.Scan(&a.Key, &a.Title, &a.Kind, &a.Content, &a.Version); err != nil {
			return nil, fmt.Errorf("about: 扫描协议条款失败：%w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("about: 遍历协议条款失败：%w", err)
	}
	return out, nil
}

// 编译期断言：本实现满足 about.Repo。
var _ about.Repo = (*AboutPGRepo)(nil)
