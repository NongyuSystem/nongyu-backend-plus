package store

// 敏感词库的存储实现（migrations/0031）。
//
// 两个职责分开：
//   - 读取（ListEnabled）：给审核器构建前缀树，只取启用的词；
//   - 管理（Create/SetEnabled/Delete/List）：给管理端增删改查。
//
// 类型与接口定义在域根（internal/content/post/moderation.go），
// 这里只提供 PG / 内存两个实现——域根不 import store，避免反向依赖。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/post"
)

// 编译期确认两个哨兵错误与域内一致（避免各写一份后漂移）。
var (
	_ = post.ErrWordExists
	_ = post.ErrWordNotFound
)

// ---------- Postgres 实现 ----------

// ModerationWordPGRepo 是 ModerationWordRepo 的 Postgres 实现。
type ModerationWordPGRepo struct {
	pool *pgxpool.Pool
}

// NewModerationWordPGRepo 构造 PG 实现。pool 为 nil 时返回 nil。
func NewModerationWordPGRepo(pool *pgxpool.Pool) *ModerationWordPGRepo {
	if pool == nil {
		return nil
	}
	return &ModerationWordPGRepo{pool: pool}
}

// 编译期确认。
var _ post.ModerationWordRepo = (*ModerationWordPGRepo)(nil)

// ListEnabled 实现 ModerationWordRepo。
func (r *ModerationWordPGRepo) ListEnabled(ctx context.Context) ([]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT word FROM moderation_words WHERE enabled ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: 查询敏感词失败: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0, 1024)
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// List 实现 ModerationWordRepo。
func (r *ModerationWordPGRepo) List(ctx context.Context) ([]post.ModerationWord, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id, word, category, enabled, source, created_at, updated_at
		   FROM moderation_words
		  ORDER BY category, word`)
	if err != nil {
		return nil, fmt.Errorf("store: 查询敏感词失败: %w", err)
	}
	defer rows.Close()

	out := make([]post.ModerationWord, 0, 256)
	for rows.Next() {
		var w post.ModerationWord
		if err := rows.Scan(&w.ID, &w.Word, &w.Category, &w.Enabled,
			&w.Source, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Create 实现 ModerationWordRepo。
func (r *ModerationWordPGRepo) Create(ctx context.Context, w post.ModerationWord) (post.ModerationWord, error) {
	word := strings.ToLower(strings.TrimSpace(w.Word))
	if word == "" {
		return post.ModerationWord{}, fmt.Errorf("store: 敏感词不能为空")
	}
	if w.Category == "" {
		w.Category = "other"
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO moderation_words (word, category, enabled, source)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (word) DO NOTHING
		 RETURNING id, word, category, enabled, source, created_at, updated_at`,
		word, w.Category, w.Enabled, w.Source,
	).Scan(&w.ID, &w.Word, &w.Category, &w.Enabled, &w.Source, &w.CreatedAt, &w.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// ON CONFLICT DO NOTHING 没返回行 = 词已存在。
		return post.ModerationWord{}, post.ErrWordExists
	}
	if err != nil {
		return post.ModerationWord{}, fmt.Errorf("store: 新增敏感词失败: %w", err)
	}
	return w, nil
}

// SetEnabled 实现 ModerationWordRepo。
func (r *ModerationWordPGRepo) SetEnabled(ctx context.Context, id int64, enabled bool) error {
	tag, err := r.pool.Exec(ctx,
		`UPDATE moderation_words SET enabled = $2, updated_at = now() WHERE id = $1`,
		id, enabled)
	if err != nil {
		return fmt.Errorf("store: 更新敏感词失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return post.ErrWordNotFound
	}
	return nil
}

// Delete 实现 ModerationWordRepo。
func (r *ModerationWordPGRepo) Delete(ctx context.Context, id int64) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM moderation_words WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: 删除敏感词失败: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return post.ErrWordNotFound
	}
	return nil
}

// ---------- 内存实现 ----------

// ModerationWordMemoryRepo 是 ModerationWordRepo 的内存实现。
//
// 用于单测与「没配 DATABASE_URL」的本地开发。
// 行为必须与 PG 版一致：同词去重、排序稳定、启停不删行。
type ModerationWordMemoryRepo struct {
	mu   sync.RWMutex
	seq  int64
	rows map[int64]post.ModerationWord
}

// NewModerationWordMemoryRepo 构造空的内存词库。
func NewModerationWordMemoryRepo() *ModerationWordMemoryRepo {
	return &ModerationWordMemoryRepo{rows: make(map[int64]post.ModerationWord)}
}

// 编译期确认。
var _ post.ModerationWordRepo = (*ModerationWordMemoryRepo)(nil)

// ListEnabled 实现 ModerationWordRepo。
func (r *ModerationWordMemoryRepo) ListEnabled(_ context.Context) ([]string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.rows))
	// 按 id 升序，与 PG 的 ORDER BY id 一致。
	ids := make([]int64, 0, len(r.rows))
	for id := range r.rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if w := r.rows[id]; w.Enabled {
			out = append(out, w.Word)
		}
	}
	return out, nil
}

// List 实现 ModerationWordRepo。
func (r *ModerationWordMemoryRepo) List(_ context.Context) ([]post.ModerationWord, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]post.ModerationWord, 0, len(r.rows))
	for _, w := range r.rows {
		out = append(out, w)
	}
	// 与 PG 的 ORDER BY category, word 一致。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Word < out[j].Word
	})
	return out, nil
}

// Create 实现 ModerationWordRepo。
func (r *ModerationWordMemoryRepo) Create(_ context.Context, w post.ModerationWord) (post.ModerationWord, error) {
	word := strings.ToLower(strings.TrimSpace(w.Word))
	if word == "" {
		return post.ModerationWord{}, fmt.Errorf("store: 敏感词不能为空")
	}
	if w.Category == "" {
		w.Category = "other"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.rows {
		if existing.Word == word {
			return post.ModerationWord{}, post.ErrWordExists
		}
	}
	r.seq++
	w.ID = r.seq
	w.Word = word
	r.rows[w.ID] = w
	return w, nil
}

// SetEnabled 实现 ModerationWordRepo。
func (r *ModerationWordMemoryRepo) SetEnabled(_ context.Context, id int64, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.rows[id]
	if !ok {
		return post.ErrWordNotFound
	}
	w.Enabled = enabled
	r.rows[id] = w
	return nil
}

// Delete 实现 ModerationWordRepo。
func (r *ModerationWordMemoryRepo) Delete(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[id]; !ok {
		return post.ErrWordNotFound
	}
	delete(r.rows, id)
	return nil
}
