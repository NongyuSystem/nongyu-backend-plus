package store

// 运行时配置的仓储实现（PG + 内存两套）。
//
// 与其它域一致：配了 DATABASE_URL 走 PG，否则走内存（重启即丢，仅本地开发）。

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/ops/rtconfig"
)

// PGRepo 是 rtconfig.Repo 的 Postgres 实现。
type PGRepo struct {
	pool *pgxpool.Pool
}

func NewPGRepo(pool *pgxpool.Pool) *PGRepo { return &PGRepo{pool: pool} }

// All 返回库里已覆盖的全部项。
func (r *PGRepo) All(ctx context.Context) (map[string]rtconfig.Item, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT key, value, note, updated_by, to_char(updated_at, 'YYYY-MM-DD"T"HH24:MI:SSOF') FROM runtime_config`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]rtconfig.Item, 8)
	for rows.Next() {
		var it rtconfig.Item
		if err := rows.Scan(&it.Key, &it.Value, &it.Note, &it.UpdatedBy, &it.UpdatedAt); err != nil {
			return nil, err
		}
		out[it.Key] = it
	}
	return out, rows.Err()
}

// Put 写入/覆盖一项。
func (r *PGRepo) Put(ctx context.Context, key string, value json.RawMessage, note, by string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO runtime_config (key, value, note, updated_by, updated_at)
		VALUES ($1,$2,$3,$4,now())
		ON CONFLICT (key) DO UPDATE SET
			value = EXCLUDED.value,
			note = EXCLUDED.note,
			updated_by = EXCLUDED.updated_by,
			updated_at = now()`,
		key, []byte(value), note, by)
	return err
}

// Delete 删除一项（幂等）。
func (r *PGRepo) Delete(ctx context.Context, key string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM runtime_config WHERE key = $1`, key)
	return err
}

// ── 内存实现 ────────────────────────────────────────────────────

// MemoryRepo 是 rtconfig.Repo 的内存实现（本地开发 / 测试）。
type MemoryRepo struct {
	mu   sync.Mutex
	data map[string]rtconfig.Item
}

func NewMemoryRepo() *MemoryRepo {
	return &MemoryRepo{data: map[string]rtconfig.Item{}}
}

func (r *MemoryRepo) All(context.Context) (map[string]rtconfig.Item, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]rtconfig.Item, len(r.data))
	for k, v := range r.data {
		out[k] = v
	}
	return out, nil
}

func (r *MemoryRepo) Put(_ context.Context, key string, value json.RawMessage, note, by string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data[key] = rtconfig.Item{
		Key: key, Value: value, Note: note,
		UpdatedBy: by, UpdatedAt: "memory",
	}
	return nil
}

func (r *MemoryRepo) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.data, key)
	return nil
}

var (
	_ rtconfig.Repo = (*PGRepo)(nil)
	_ rtconfig.Repo = (*MemoryRepo)(nil)
)
