package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/friend"
)

// FriendMemoryRepo 是 friend.Repo 的内存实现（默认回落 / 测试用，重启即丢）。
//
// 所有方法共用一把互斥锁：Accept / Block / RemoveFriend 这类「多行一起改」的操作
// 在锁内一次完成，等价于 PG 实现里的事务；唯一约束（同向 pending）也在锁内判。
type FriendMemoryRepo struct {
	mu     sync.Mutex
	nowFn  func() time.Time
	nextID int64
	reqs   map[int64]*friend.Request
	// friends[a][b] = 创建时间；一段关系存两侧。
	friends map[int64]map[int64]time.Time
	// blocks[a][b] = a 拉黑 b 的时间。
	blocks map[int64]map[int64]time.Time
}

// NewFriendMemoryRepo 构造内存仓储。now 可为 nil，默认 time.Now（仅补零值时间）。
func NewFriendMemoryRepo(now func() time.Time) *FriendMemoryRepo {
	if now == nil {
		now = time.Now
	}
	return &FriendMemoryRepo{
		nowFn:   now,
		reqs:    map[int64]*friend.Request{},
		friends: map[int64]map[int64]time.Time{},
		blocks:  map[int64]map[int64]time.Time{},
	}
}

var _ friend.Repo = (*FriendMemoryRepo)(nil)

func cloneReq(r *friend.Request) *friend.Request { c := *r; return &c }

func (r *FriendMemoryRepo) pendingLocked(from, to int64) *friend.Request {
	for _, q := range r.reqs {
		if q.FromUserID == from && q.ToUserID == to && q.Status == friend.StatusPending {
			return q
		}
	}
	return nil
}

func (r *FriendMemoryRepo) blockedLocked(a, b int64) bool {
	_, ab := r.blocks[a][b]
	_, ba := r.blocks[b][a]
	return ab || ba
}

func (r *FriendMemoryRepo) linkLocked(a, b int64, at time.Time) {
	for _, p := range [][2]int64{{a, b}, {b, a}} {
		if r.friends[p[0]] == nil {
			r.friends[p[0]] = map[int64]time.Time{}
		}
		if _, ok := r.friends[p[0]][p[1]]; !ok {
			r.friends[p[0]][p[1]] = at
		}
	}
}

// CreateRequest 实现 friend.Repo。
func (r *FriendMemoryRepo) CreateRequest(_ context.Context, q *friend.Request) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pendingLocked(q.FromUserID, q.ToUserID) != nil {
		return apperr.Errorf(apperr.CodeConflict, "已发送过申请，请等待对方处理")
	}
	now := r.nowFn()
	if q.CreatedAt.IsZero() {
		q.CreatedAt = now
	}
	if q.UpdatedAt.IsZero() {
		q.UpdatedAt = q.CreatedAt
	}
	if q.Status == "" {
		q.Status = friend.StatusPending
	}
	r.nextID++
	q.ID = r.nextID
	r.reqs[q.ID] = cloneReq(q)
	return nil
}

// FindPending 实现 friend.Repo。
func (r *FriendMemoryRepo) FindPending(_ context.Context, from, to int64) (*friend.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if q := r.pendingLocked(from, to); q != nil {
		return cloneReq(q), nil
	}
	return nil, nil
}

func pageAfter(after friend.PageCursor, t time.Time, id int64) bool {
	if after.IsZero() {
		return true
	}
	return t.Before(after.CreatedAt) || (t.Equal(after.CreatedAt) && id < after.ID)
}

// ListRequests 实现 friend.Repo。
func (r *FriendMemoryRepo) ListRequests(_ context.Context, f friend.RequestFilter, after friend.PageCursor, limit int) ([]*friend.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rows []*friend.Request
	for _, q := range r.reqs {
		if f.Direction == friend.DirIncoming && q.ToUserID != f.UserID {
			continue
		}
		if f.Direction == friend.DirOutgoing && q.FromUserID != f.UserID {
			continue
		}
		if f.PendingOnly && q.Status != friend.StatusPending {
			continue
		}
		if !pageAfter(after, q.CreatedAt, q.ID) {
			continue
		}
		rows = append(rows, cloneReq(q))
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// transition 校验归属与 pending 状态并迁移到 to；调用方持锁。
// owner 为有权操作者（接收人或申请人），byRecipient 指明比对哪一侧。
func (r *FriendMemoryRepo) transitionLocked(id, actor int64, byRecipient bool, to friend.RequestStatus, at time.Time) (*friend.Request, error) {
	q, ok := r.reqs[id]
	if !ok || (byRecipient && q.ToUserID != actor) || (!byRecipient && q.FromUserID != actor) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "申请不存在")
	}
	if q.Status != friend.StatusPending {
		return nil, apperr.Errorf(apperr.CodeConflict, "申请已处理")
	}
	q.Status = to
	q.UpdatedAt = at
	return q, nil
}

// AcceptRequest 实现 friend.Repo：整个过程在同一把锁内，原子。
func (r *FriendMemoryRepo) AcceptRequest(_ context.Context, id, to int64, at time.Time) (*friend.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, ok := r.reqs[id]
	if !ok || q.ToUserID != to {
		return nil, apperr.Errorf(apperr.CodeNotFound, "申请不存在")
	}
	if q.Status != friend.StatusPending {
		return nil, apperr.Errorf(apperr.CodeConflict, "申请已处理")
	}
	if r.blockedLocked(q.FromUserID, q.ToUserID) {
		return nil, apperr.Errorf(apperr.CodeForbidden, "无法添加该用户")
	}
	q.Status = friend.StatusAccepted
	q.UpdatedAt = at
	r.linkLocked(q.FromUserID, q.ToUserID, at)
	return cloneReq(q), nil
}

// RejectRequest 实现 friend.Repo。
func (r *FriendMemoryRepo) RejectRequest(_ context.Context, id, to int64, at time.Time) (*friend.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, err := r.transitionLocked(id, to, true, friend.StatusRejected, at)
	if err != nil {
		return nil, err
	}
	return cloneReq(q), nil
}

// CancelRequest 实现 friend.Repo。
func (r *FriendMemoryRepo) CancelRequest(_ context.Context, id, from int64, at time.Time) (*friend.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, err := r.transitionLocked(id, from, false, friend.StatusCanceled, at)
	if err != nil {
		return nil, err
	}
	return cloneReq(q), nil
}

// ListFriends 实现 friend.Repo。
func (r *FriendMemoryRepo) ListFriends(_ context.Context, userID int64, after friend.PageCursor, limit int) ([]*friend.Friendship, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rows []*friend.Friendship
	for fid, at := range r.friends[userID] {
		if pageAfter(after, at, fid) {
			rows = append(rows, &friend.Friendship{UserID: userID, FriendID: fid, CreatedAt: at})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].FriendID > rows[j].FriendID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// AreFriends 实现 friend.Repo。
func (r *FriendMemoryRepo) AreFriends(_ context.Context, a, b int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.friends[a][b]
	return ok, nil
}

// RemoveFriend 实现 friend.Repo。
func (r *FriendMemoryRepo) RemoveFriend(_ context.Context, a, b int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ab := r.friends[a][b]
	_, ba := r.friends[b][a]
	if !ab && !ba {
		return apperr.Errorf(apperr.CodeNotFound, "好友不存在")
	}
	delete(r.friends[a], b)
	delete(r.friends[b], a)
	return nil
}

// IsBlocked 实现 friend.Repo。
func (r *FriendMemoryRepo) IsBlocked(_ context.Context, a, b int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blockedLocked(a, b), nil
}

// Block 实现 friend.Repo：拉黑 + 断好友 + 作废 pending 同在一把锁内。
func (r *FriendMemoryRepo) Block(_ context.Context, me, target int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.blocks[me] == nil {
		r.blocks[me] = map[int64]time.Time{}
	}
	if _, ok := r.blocks[me][target]; !ok {
		r.blocks[me][target] = at
	}
	delete(r.friends[me], target)
	delete(r.friends[target], me)
	for _, q := range r.reqs {
		if q.Status != friend.StatusPending {
			continue
		}
		if (q.FromUserID == me && q.ToUserID == target) || (q.FromUserID == target && q.ToUserID == me) {
			q.Status = friend.StatusCanceled
			q.UpdatedAt = at
		}
	}
	return nil
}

// Unblock 实现 friend.Repo。
func (r *FriendMemoryRepo) Unblock(_ context.Context, me, target int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.blocks[me], target)
	return nil
}

// ListBlocks 实现 friend.Repo。
func (r *FriendMemoryRepo) ListBlocks(_ context.Context, me int64, after friend.PageCursor, limit int) ([]*friend.Block, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rows []*friend.Block
	for bid, at := range r.blocks[me] {
		if pageAfter(after, at, bid) {
			rows = append(rows, &friend.Block{UserID: me, BlockedID: bid, CreatedAt: at})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].BlockedID > rows[j].BlockedID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
