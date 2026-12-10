package friend

import (
	"context"
	"time"
)

// Repo 是好友域的存储抽象。
//
// 约定：
//   - 所有 id 参数均已由 Service 校验为正数；
//   - 「找不到 / 不属于调用者」统一返回 apperr.CodeNotFound（不区分，防探测）；
//   - 标注「原子」的方法必须在一个事务（PG）或同一把锁（内存）内完成，
//     失败时不留半截状态；
//   - 分页方法按 (created_at, id) 倒序，after 非零时返回严格排在其后的行。
type Repo interface {
	// CreateRequest 插入一条 pending 申请并回填 ID。
	// 同方向已有 pending（uq_friend_requests_pending）→ apperr.CodeConflict。
	// 并发下两个相同申请只会有一个成功，另一个得到 CodeConflict。
	CreateRequest(ctx context.Context, r *Request) error

	// FindPending 返回 from→to 方向的 pending 申请；没有则返回 (nil, nil)。
	FindPending(ctx context.Context, from, to int64) (*Request, error)

	// ListRequests 按过滤条件倒序分页。
	ListRequests(ctx context.Context, f RequestFilter, after PageCursor, limit int) ([]*Request, error)

	// AcceptRequest 原子地：校验申请存在且 to_user==to（否则 CodeNotFound）、
	// 状态为 pending（否则 CodeConflict）、双方任一方向无拉黑（否则 CodeForbidden），
	// 然后置 accepted 并写两行 friendships（已存在则忽略）。
	// 并发 Accept 同一申请只有一个成功，其余得到 CodeConflict。
	AcceptRequest(ctx context.Context, id, to int64, at time.Time) (*Request, error)

	// RejectRequest 只有 to_user 能拒绝 pending 申请；
	// 不存在或不属于 to → CodeNotFound，非 pending → CodeConflict。原子。
	RejectRequest(ctx context.Context, id, to int64, at time.Time) (*Request, error)

	// CancelRequest 只有 from_user 能撤回 pending 申请；错误语义同 RejectRequest。原子。
	CancelRequest(ctx context.Context, id, from int64, at time.Time) (*Request, error)

	// ListFriends 返回 userID 的好友，(created_at, friend_id) 倒序分页。
	ListFriends(ctx context.Context, userID int64, after PageCursor, limit int) ([]*Friendship, error)

	// AreFriends 判断 a、b 是否互为好友（只读，单侧查询）。
	AreFriends(ctx context.Context, a, b int64) (bool, error)

	// RemoveFriend 原子地删除 a、b 之间的两行；一行都没有 → CodeNotFound。
	RemoveFriend(ctx context.Context, a, b int64) error

	// IsBlocked 判断 a、b 之间**任一方向**是否存在拉黑（只读）。
	IsBlocked(ctx context.Context, a, b int64) (bool, error)

	// Block 原子地：插入 user_blocks（已存在视为成功）、删除双向 friendships、
	// 把双方之间所有 pending 申请置 canceled。
	Block(ctx context.Context, me, target int64, at time.Time) error

	// Unblock 删除 me→target 的拉黑记录；不存在也成功（幂等）。
	// 只删自己拉黑的方向，对方对我的拉黑不受影响。
	Unblock(ctx context.Context, me, target int64) error

	// ListBlocks 返回 me 拉黑的人，(created_at, blocked_id) 倒序分页。
	ListBlocks(ctx context.Context, me int64, after PageCursor, limit int) ([]*Block, error)
}
