package store

// feed 的回灌状态 PG 实现（单行表）。

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
)

// IngestStatePGRepo 是 feed.IngestStateRepo 的 PG 实现。
type IngestStatePGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// 编译期断言。
var _ feed.IngestStateRepo = (*IngestStatePGRepo)(nil)

// NewIngestStatePGRepo 构造回灌状态仓储。
func NewIngestStatePGRepo(pool *pgxpool.Pool, now func() time.Time) *IngestStatePGRepo {
	if now == nil {
		now = time.Now
	}
	return &IngestStatePGRepo{pool: pool, nowFn: now}
}

// Get 读当前状态（单行）。
//
// 表里恒有一行（迁移 0026 插入了 id=1），所以不需要处理「无行」的情况；
// 万一被误删，QueryRow 会返回 ErrNoRows，这里当成零值处理而不是报错——
// 零值意味着「从未回灌」，正好触发首次刷新。
func (r *IngestStatePGRepo) Get(ctx context.Context) (feed.IngestState, error) {
	const q = `
SELECT last_ingest_at, last_offer_at, last_fail_at, last_error, ingest_count, updated_at
FROM feed_ingest_state WHERE id = 1`

	var st feed.IngestState
	err := r.pool.QueryRow(ctx, q).Scan(
		&st.LastIngestAt, &st.LastOfferAt, &st.LastFailAt,
		&st.LastError, &st.IngestCount, &st.UpdatedAt,
	)
	if err != nil {
		// 行不存在时返回零值（等价于「从未回灌」），不阻断 /feed。
		return feed.IngestState{}, nil
	}
	return st, nil
}

// MarkIngested 记录一次成功回灌。
//
// 同时清空 last_error：成功后旧的失败原因已无意义，
// 留着会让人误以为还在失败。
func (r *IngestStatePGRepo) MarkIngested(ctx context.Context, at time.Time) error {
	const q = `
UPDATE feed_ingest_state
SET last_ingest_at = $1,
    ingest_count   = ingest_count + 1,
    last_error     = '',
    updated_at     = $1
WHERE id = 1`

	if _, err := r.pool.Exec(ctx, q, at); err != nil {
		return fmt.Errorf("feed: 记录回灌成功失败：%w", err)
	}
	return nil
}

// MarkOffered 记录一次「已下发配方」。
func (r *IngestStatePGRepo) MarkOffered(ctx context.Context, at time.Time) error {
	const q = `
UPDATE feed_ingest_state
SET last_offer_at = $1, updated_at = $1
WHERE id = 1`

	if _, err := r.pool.Exec(ctx, q, at); err != nil {
		return fmt.Errorf("feed: 记录下发配方失败：%w", err)
	}
	return nil
}

// MarkFailed 记录一次回灌失败。
func (r *IngestStatePGRepo) MarkFailed(ctx context.Context, at time.Time, reason string) error {
	const q = `
UPDATE feed_ingest_state
SET last_fail_at = $1, last_error = $2, updated_at = $1
WHERE id = 1`

	if _, err := r.pool.Exec(ctx, q, at, reason); err != nil {
		return fmt.Errorf("feed: 记录回灌失败失败：%w", err)
	}
	return nil
}
