// Package store 提供教务域的 Postgres 实现。
//
// 分层约定（与其它域一致）：域根只定义接口与业务规则，具体 SQL 住在这里。
// 域根不能 import 本包，本包可以 import 域根。
package store

// 教务缓存持久层（L2）的 Postgres 实现。
//
// 设计取舍：
//
//   - **upsert 而不是 insert**：同一用户同一类型只保留最新一条。
//     历史版本没有查询需求，留着只会让表无限膨胀。
//   - **payload 存 jsonb**：便于将来直接写 SQL 排查（`payload->>'gpa'`）。
//     注意写入时仍是原样字节，不做结构解析——解析责任在应用层。
//   - **Load 返回 (nil, nil) 表示不存在**，不返回错误。调用方据此区分
//     「库里没有」和「库挂了」：前者是正常未命中，后者要记日志告警。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/school/jiaowu"
)

// Persist 是 jiaowu.PersistStore 的 Postgres 实现。
type Persist struct {
	pool *pgxpool.Pool
}

// NewPersist 构造持久层。pool 为 nil 时返回 nil——
// 装配层据此判断「没配数据库就不启用持久层」，而不是注入一个会 panic 的对象。
func NewPersist(pool *pgxpool.Pool) *Persist {
	if pool == nil {
		return nil
	}
	return &Persist{pool: pool}
}

// 编译期确认接口实现。
var _ jiaowu.PersistStore = (*Persist)(nil)

// Save 写入或覆盖一条缓存记录。
func (p *Persist) Save(ctx context.Context, rec jiaowu.PersistRecord) error {
	if p == nil || p.pool == nil {
		return fmt.Errorf("jiaowu/store: 未配置数据库连接池")
	}
	const q = `
INSERT INTO jiaowu_cache_persist
    (user_id, data_type, payload, fetched_at, expires_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, data_type) DO UPDATE SET
    payload    = EXCLUDED.payload,
    fetched_at = EXCLUDED.fetched_at,
    expires_at = EXCLUDED.expires_at,
    updated_at = now()`
	_, err := p.pool.Exec(ctx, q,
		rec.UserID, rec.DataType, rec.Payload, rec.FetchedAt, rec.ExpiresAt)
	if err != nil {
		return fmt.Errorf("jiaowu/store: 写缓存持久层失败: %w", err)
	}
	return nil
}

// Load 读一条缓存记录。不存在时返回 (nil, nil)——不是错误。
func (p *Persist) Load(ctx context.Context, userID string, dt jiaowu.DataType) (*jiaowu.PersistRecord, error) {
	if p == nil || p.pool == nil {
		return nil, fmt.Errorf("jiaowu/store: 未配置数据库连接池")
	}
	const q = `
SELECT user_id, data_type, payload, fetched_at, expires_at
FROM jiaowu_cache_persist
WHERE user_id = $1 AND data_type = $2`
	var rec jiaowu.PersistRecord
	err := p.pool.QueryRow(ctx, q, userID, string(dt)).Scan(
		&rec.UserID, &rec.DataType, &rec.Payload, &rec.FetchedAt, &rec.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("jiaowu/store: 读缓存持久层失败: %w", err)
	}
	return &rec, nil
}

// Delete 删除一条。不存在时不算错误（幂等）。
func (p *Persist) Delete(ctx context.Context, userID string, dt jiaowu.DataType) error {
	if p == nil || p.pool == nil {
		return fmt.Errorf("jiaowu/store: 未配置数据库连接池")
	}
	const q = `DELETE FROM jiaowu_cache_persist WHERE user_id = $1 AND data_type = $2`
	if _, err := p.pool.Exec(ctx, q, userID, string(dt)); err != nil {
		return fmt.Errorf("jiaowu/store: 删缓存持久层失败: %w", err)
	}
	return nil
}

// PurgeExpired 删除已过保留期的记录，返回删除条数。
//
// 分批删（limit）而不是一次删光：数据量大时一次性 DELETE 会长时间持锁，
// 影响正常读写。清理是后台任务，慢一点没关系。
func (p *Persist) PurgeExpired(ctx context.Context, now time.Time, limit int) (int, error) {
	if p == nil || p.pool == nil {
		return 0, fmt.Errorf("jiaowu/store: 未配置数据库连接池")
	}
	if limit <= 0 {
		limit = 1000
	}
	// 用子查询 + LIMIT 限定单批，避免一次删太多。
	const q = `
DELETE FROM jiaowu_cache_persist
WHERE id IN (
    SELECT id FROM jiaowu_cache_persist
    WHERE expires_at < $1
    ORDER BY expires_at
    LIMIT $2
)`
	tag, err := p.pool.Exec(ctx, q, now, limit)
	if err != nil {
		return 0, fmt.Errorf("jiaowu/store: 清理过期缓存失败: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
