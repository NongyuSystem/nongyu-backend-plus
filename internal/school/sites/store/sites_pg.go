package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/school/sites"
)

// PGRepo 是 sites.Repo 的 PostgreSQL 实现，与 MemoryRepo 行为逐条对齐。
type PGRepo struct {
	pool *pgxpool.Pool
}

func NewPGRepo(pool *pgxpool.Pool) *PGRepo { return &PGRepo{pool: pool} }

const siteColumns = `id, name, url, description, sort_order, enabled`

func scanSite(row pgx.Row) (sites.Site, error) {
	var s sites.Site
	if err := row.Scan(&s.ID, &s.Name, &s.URL, &s.Description, &s.SortOrder, &s.Enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sites.Site{}, sites.ErrNotFound
		}
		return sites.Site{}, err
	}
	return s, nil
}

func (r *PGRepo) List(ctx context.Context) ([]sites.Site, error) {
	return r.query(ctx, `SELECT `+siteColumns+` FROM school_sites
		WHERE enabled = true ORDER BY sort_order ASC, id ASC`)
}

func (r *PGRepo) All(ctx context.Context) ([]sites.Site, error) {
	return r.query(ctx, `SELECT `+siteColumns+` FROM school_sites
		ORDER BY sort_order ASC, id ASC`)
}

func (r *PGRepo) query(ctx context.Context, sql string) ([]sites.Site, error) {
	rows, err := r.pool.Query(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("sites: 查询失败：%w", err)
	}
	defer rows.Close()
	out := make([]sites.Site, 0, 8)
	for rows.Next() {
		s, serr := scanSite(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *PGRepo) Get(ctx context.Context, id int64) (sites.Site, error) {
	return scanSite(r.pool.QueryRow(ctx, `SELECT `+siteColumns+` FROM school_sites WHERE id = $1`, id))
}

func (r *PGRepo) Create(ctx context.Context, s *sites.Site) error {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO school_sites (name, url, description, sort_order, enabled)
		VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		s.Name, s.URL, s.Description, s.SortOrder, s.Enabled,
	).Scan(&s.ID)
	if err != nil {
		return fmt.Errorf("sites: 新增失败：%w", err)
	}
	return nil
}

func (r *PGRepo) Update(ctx context.Context, s *sites.Site) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE school_sites
		   SET name=$2, url=$3, description=$4, sort_order=$5, enabled=$6, updated_at=now()
		 WHERE id=$1`,
		s.ID, s.Name, s.URL, s.Description, s.SortOrder, s.Enabled,
	)
	if err != nil {
		return fmt.Errorf("sites: 更新失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return sites.ErrNotFound
	}
	return nil
}

func (r *PGRepo) Delete(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM school_sites WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("sites: 删除失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return sites.ErrNotFound
	}
	return nil
}

func (r *PGRepo) GetSteps(ctx context.Context, siteID int64) ([]sites.CookieStep, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT title, url, note FROM school_site_steps
		 WHERE site_id=$1 ORDER BY step_index ASC`, siteID)
	if err != nil {
		return nil, fmt.Errorf("sites: 查询步骤失败：%w", err)
	}
	defer rows.Close()
	out := make([]sites.CookieStep, 0, 4)
	for rows.Next() {
		var st sites.CookieStep
		if err := rows.Scan(&st.Title, &st.URL, &st.Note); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (r *PGRepo) SetSteps(ctx context.Context, siteID int64, steps []sites.CookieStep) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM school_site_steps WHERE site_id=$1`, siteID); err != nil {
		return fmt.Errorf("sites: 清空步骤失败：%w", err)
	}
	for i, st := range steps {
		if _, err := tx.Exec(ctx, `
			INSERT INTO school_site_steps (site_id, step_index, title, url, note)
			VALUES ($1,$2,$3,$4,$5)`,
			siteID, i, st.Title, st.URL, st.Note,
		); err != nil {
			return fmt.Errorf("sites: 写入第 %d 步失败：%w", i+1, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("sites: 提交步骤失败：%w", err)
	}
	return nil
}

var _ sites.Repo = (*PGRepo)(nil)
