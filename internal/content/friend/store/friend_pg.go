package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/friend"
)

// FriendPGRepo 是 friend.Repo 的 PostgreSQL 实现，落 migrations/0019_friend_chat.sql
// 的 friend_requests / friendships / user_blocks 三张表。
//
// 并发正确性来自数据库而非进程内锁（多实例同样成立）：
//   - 同向 pending 唯一：uq_friend_requests_pending 的 23505 映射为 CodeConflict；
//   - Accept：事务内 SELECT ... FOR UPDATE 锁住申请行，并发的第二个 Accept 等锁后
//     看到 accepted，得到 CodeConflict；
//   - Block：事务内「写拉黑 → 作废 pending → 删好友」；加锁顺序（先申请行、后好友行）
//     与 Accept 一致，避免死锁。
type FriendPGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// NewFriendPGRepo 构造 PG 好友仓储。pool 不得为 nil；now 可为 nil，默认 time.Now。
func NewFriendPGRepo(pool *pgxpool.Pool, now func() time.Time) *FriendPGRepo {
	if now == nil {
		now = time.Now
	}
	return &FriendPGRepo{pool: pool, nowFn: now}
}

var _ friend.Repo = (*FriendPGRepo)(nil)

// requestColumns 是读路径列清单，顺序与 scanRequest 一一对应（不用 SELECT *）。
const requestColumns = `id, from_user_id, to_user_id, message, status, created_at, updated_at`

func scanRequest(row pgx.Row) (*friend.Request, error) {
	var q friend.Request
	var st string
	if err := row.Scan(&q.ID, &q.FromUserID, &q.ToUserID, &q.Message, &st, &q.CreatedAt, &q.UpdatedAt); err != nil {
		return nil, err
	}
	q.Status = friend.RequestStatus(st)
	return &q, nil
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// CreateRequest 实现 friend.Repo。
func (r *FriendPGRepo) CreateRequest(ctx context.Context, q *friend.Request) error {
	if q.CreatedAt.IsZero() {
		q.CreatedAt = r.nowFn()
	}
	if q.UpdatedAt.IsZero() {
		q.UpdatedAt = q.CreatedAt
	}
	if q.Status == "" {
		q.Status = friend.StatusPending
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO friend_requests (from_user_id, to_user_id, message, status, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		q.FromUserID, q.ToUserID, q.Message, string(q.Status), q.CreatedAt, q.UpdatedAt).Scan(&q.ID)
	if err != nil {
		if isUniqueViolation(err) {
			return apperr.Errorf(apperr.CodeConflict, "已发送过申请，请等待对方处理")
		}
		return err
	}
	return nil
}

// FindPending 实现 friend.Repo。
func (r *FriendPGRepo) FindPending(ctx context.Context, from, to int64) (*friend.Request, error) {
	q, err := scanRequest(r.pool.QueryRow(ctx,
		`SELECT `+requestColumns+` FROM friend_requests
		 WHERE from_user_id = $1 AND to_user_id = $2 AND status = 'pending'`, from, to))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return q, err
}

// ListRequests 实现 friend.Repo。
func (r *FriendPGRepo) ListRequests(ctx context.Context, f friend.RequestFilter, after friend.PageCursor, limit int) ([]*friend.Request, error) {
	col := "to_user_id"
	if f.Direction == friend.DirOutgoing {
		col = "from_user_id"
	}
	// col 只来自上面两个常量，不拼接外部输入。
	rows, err := r.pool.Query(ctx,
		`SELECT `+requestColumns+` FROM friend_requests
		 WHERE `+col+` = $1
		   AND (NOT $2::boolean OR status = 'pending')
		   AND ($3::boolean OR (created_at, id) < ($4::timestamptz, $5::bigint))
		 ORDER BY created_at DESC, id DESC
		 LIMIT $6`,
		f.UserID, f.PendingOnly, after.IsZero(), after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*friend.Request
	for rows.Next() {
		q, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// AcceptRequest 实现 friend.Repo：单事务内锁申请行 → 校验 → 置 accepted → 写两行好友。
func (r *FriendPGRepo) AcceptRequest(ctx context.Context, id, to int64, at time.Time) (*friend.Request, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var from, toDB int64
	var status string
	err = tx.QueryRow(ctx,
		`SELECT from_user_id, to_user_id, status FROM friend_requests WHERE id = $1 FOR UPDATE`, id).
		Scan(&from, &toDB, &status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && toDB != to) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "申请不存在")
	}
	if err != nil {
		return nil, err
	}
	if status != string(friend.StatusPending) {
		return nil, apperr.Errorf(apperr.CodeConflict, "申请已处理")
	}
	var blocked bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM user_blocks
		   WHERE (user_id = $1 AND blocked_id = $2) OR (user_id = $2 AND blocked_id = $1))`,
		from, toDB).Scan(&blocked); err != nil {
		return nil, err
	}
	if blocked {
		return nil, apperr.Errorf(apperr.CodeForbidden, "无法添加该用户")
	}
	q, err := scanRequest(tx.QueryRow(ctx,
		`UPDATE friend_requests SET status = 'accepted', updated_at = $2 WHERE id = $1
		 RETURNING `+requestColumns, id, at))
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO friendships (user_id, friend_id, created_at)
		 VALUES ($1, $2, $3), ($2, $1, $3) ON CONFLICT DO NOTHING`, from, toDB, at); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return q, nil
}

// transition 把 pending 申请迁到 target 状态。actorCol 是归属列（to_user_id / from_user_id），
// 只来自内部常量。单条 UPDATE 自带原子性；失败时再查一次区分 NotFound / Conflict。
func (r *FriendPGRepo) transition(ctx context.Context, id, actor int64, actorCol string, target friend.RequestStatus, at time.Time) (*friend.Request, error) {
	q, err := scanRequest(r.pool.QueryRow(ctx,
		`UPDATE friend_requests SET status = $3, updated_at = $4
		 WHERE id = $1 AND `+actorCol+` = $2 AND status = 'pending'
		 RETURNING `+requestColumns, id, actor, string(target), at))
	if err == nil {
		return q, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var exists bool
	if err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM friend_requests WHERE id = $1 AND `+actorCol+` = $2)`, id, actor).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, apperr.Errorf(apperr.CodeNotFound, "申请不存在")
	}
	return nil, apperr.Errorf(apperr.CodeConflict, "申请已处理")
}

// RejectRequest 实现 friend.Repo。
func (r *FriendPGRepo) RejectRequest(ctx context.Context, id, to int64, at time.Time) (*friend.Request, error) {
	return r.transition(ctx, id, to, "to_user_id", friend.StatusRejected, at)
}

// CancelRequest 实现 friend.Repo。
func (r *FriendPGRepo) CancelRequest(ctx context.Context, id, from int64, at time.Time) (*friend.Request, error) {
	return r.transition(ctx, id, from, "from_user_id", friend.StatusCanceled, at)
}

// ListFriends 实现 friend.Repo。
func (r *FriendPGRepo) ListFriends(ctx context.Context, userID int64, after friend.PageCursor, limit int) ([]*friend.Friendship, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT user_id, friend_id, created_at FROM friendships
		 WHERE user_id = $1
		   AND ($2::boolean OR (created_at, friend_id) < ($3::timestamptz, $4::bigint))
		 ORDER BY created_at DESC, friend_id DESC LIMIT $5`,
		userID, after.IsZero(), after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*friend.Friendship
	for rows.Next() {
		var f friend.Friendship
		if err := rows.Scan(&f.UserID, &f.FriendID, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

// AreFriends 实现 friend.Repo。
func (r *FriendPGRepo) AreFriends(ctx context.Context, a, b int64) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM friendships WHERE user_id = $1 AND friend_id = $2)`, a, b).Scan(&ok)
	return ok, err
}

// RemoveFriend 实现 friend.Repo：一条 DELETE 删两行，天然原子。
func (r *FriendPGRepo) RemoveFriend(ctx context.Context, a, b int64) error {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM friendships WHERE (user_id = $1 AND friend_id = $2) OR (user_id = $2 AND friend_id = $1)`, a, b)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "好友不存在")
	}
	return nil
}

// IsBlocked 实现 friend.Repo。
func (r *FriendPGRepo) IsBlocked(ctx context.Context, a, b int64) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM user_blocks
		   WHERE (user_id = $1 AND blocked_id = $2) OR (user_id = $2 AND blocked_id = $1))`, a, b).Scan(&ok)
	return ok, err
}

// Block 实现 friend.Repo：同一事务内写拉黑、作废 pending、删好友。
func (r *FriendPGRepo) Block(ctx context.Context, me, target int64, at time.Time) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO user_blocks (user_id, blocked_id, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		me, target, at); err != nil {
		return err
	}
	// 先作废 pending（会等待并发 Accept 持有的申请行锁），再删好友：
	// 这样即使 Accept 抢先提交，随后的删除也能把刚建立的关系清掉。
	if _, err := tx.Exec(ctx,
		`UPDATE friend_requests SET status = 'canceled', updated_at = $3
		 WHERE status = 'pending'
		   AND ((from_user_id = $1 AND to_user_id = $2) OR (from_user_id = $2 AND to_user_id = $1))`,
		me, target, at); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM friendships WHERE (user_id = $1 AND friend_id = $2) OR (user_id = $2 AND friend_id = $1)`,
		me, target); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Unblock 实现 friend.Repo。
func (r *FriendPGRepo) Unblock(ctx context.Context, me, target int64) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM user_blocks WHERE user_id = $1 AND blocked_id = $2`, me, target)
	return err
}

// ListBlocks 实现 friend.Repo。
func (r *FriendPGRepo) ListBlocks(ctx context.Context, me int64, after friend.PageCursor, limit int) ([]*friend.Block, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT user_id, blocked_id, created_at FROM user_blocks
		 WHERE user_id = $1
		   AND ($2::boolean OR (created_at, blocked_id) < ($3::timestamptz, $4::bigint))
		 ORDER BY created_at DESC, blocked_id DESC LIMIT $5`,
		me, after.IsZero(), after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*friend.Block
	for rows.Next() {
		var b friend.Block
		if err := rows.Scan(&b.UserID, &b.BlockedID, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}
