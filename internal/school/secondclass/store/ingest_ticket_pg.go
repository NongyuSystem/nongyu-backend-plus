package store

// 回灌票据账本的 PG 实现。
//
// ## 一次性为什么必须靠数据库
//
// 「严格一次性」要求「判定未用过」与「标记已用」在**同一个原子操作**里完成。
// 分成两步（先 SELECT 再 UPDATE）会在并发下被绕穿：两个请求同时读到
// consumed_at IS NULL，然后都成功提交。
//
// 这里用 `UPDATE ... WHERE consumed_at IS NULL RETURNING` 一步到位：
// 只有真正把 NULL 改成时间戳的那个请求能拿到 RETURNING 行，
// 另一个会拿到零行，据此判定「已被使用」。
//
// ## 为什么还要查过期
//
// 过期判定放在同一个 UPDATE 里用 `expires_at > $2` 条件完成，
// 避免「先查过期再消费」之间的竞态。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/school/secondclass"
)

// IngestTicketPGRepo 是 secondclass.IngestTicketLedger 的 PG 实现。
type IngestTicketPGRepo struct {
	pool *pgxpool.Pool
}

// NewIngestTicketPGRepo 构造账本。pool 为 nil 时调用方应改用内存实现。
func NewIngestTicketPGRepo(pool *pgxpool.Pool) *IngestTicketPGRepo {
	return &IngestTicketPGRepo{pool: pool}
}

// Issue 登记一张新签发的票据。
//
// nonce 冲突时返回错误：正常情况下 nonce 是 18 字节随机，不可能撞。
// 真撞了说明随机源有问题，此时**宁可让签发失败**也不要静默复用。
func (r *IngestTicketPGRepo) Issue(nonce, userID, dataType string,
	issuedAt, expiresAt time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const q = `
INSERT INTO secondclass_ingest_tickets
    (nonce, user_id, data_type, issued_at, expires_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (nonce) DO NOTHING`

	tag, err := r.pool.Exec(ctx, q, nonce, userID, dataType, issuedAt, expiresAt)
	if err != nil {
		return fmt.Errorf("secondclass: 登记回灌票据失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("secondclass: 票据 nonce 重复（%s）", nonce)
	}
	return nil
}

// Consume 原子地把票据标记为已用，并返回票据绑定的 userID。
//
// 一条 UPDATE 同时完成三件事：判未用、判未过期、标记已用。
// 零行返回时再查一次原因，用于给出精确错误码（已用 / 已过期 / 不存在）。
func (r *IngestTicketPGRepo) Consume(nonce string, now time.Time) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const q = `
UPDATE secondclass_ingest_tickets
SET consumed_at = $2
WHERE nonce = $1
  AND consumed_at IS NULL
  AND expires_at > $2
RETURNING user_id::text`

	var userID string
	err := r.pool.QueryRow(ctx, q, nonce, now).Scan(&userID)
	if err == nil {
		return userID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("secondclass: 消费回灌票据失败：%w", err)
	}

	// 零行：查清是哪一种情况，给出精确错误。
	var (
		consumedAt *time.Time
		expiresAt  time.Time
	)
	const probe = `
SELECT consumed_at, expires_at FROM secondclass_ingest_tickets WHERE nonce = $1`
	if perr := r.pool.QueryRow(ctx, probe, nonce).Scan(&consumedAt, &expiresAt); perr != nil {
		if errors.Is(perr, pgx.ErrNoRows) {
			return "", secondclass.ErrIngestTicketMissing
		}
		return "", fmt.Errorf("secondclass: 查询回灌票据失败：%w", perr)
	}
	if consumedAt != nil {
		return "", secondclass.ErrIngestTicketUsed
	}
	if !expiresAt.After(now) {
		return "", secondclass.ErrIngestTicketExpired
	}
	// 理论上不可达（UPDATE 的判据与 probe 一致），保守当作无效。
	return "", secondclass.ErrIngestTicketInvalid
}

// MarkAccepted 回填本次提交成功的条数。
//
// 失败不影响入库结果：这只是对账用的旁路信息。
// 但也不静默吞掉——调用方可以记日志。
func (r *IngestTicketPGRepo) MarkAccepted(nonce string, accepted int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const q = `UPDATE secondclass_ingest_tickets SET accepted = $2 WHERE nonce = $1`
	if _, err := r.pool.Exec(ctx, q, nonce, accepted); err != nil {
		return fmt.Errorf("secondclass: 回填票据条数失败：%w", err)
	}
	return nil
}

// 确保接口被实现（编译期断言）。
var _ secondclass.IngestTicketLedger = (*IngestTicketPGRepo)(nil)
