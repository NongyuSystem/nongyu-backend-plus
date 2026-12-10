package store_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/friend"
	"nongyu-backend-plus/internal/content/friend/store"
)

func newFriendPGRepo(t *testing.T) (*store.FriendPGRepo, *pgxpool.Pool) {
	t.Helper()
	pool := newPGTestPool(t)
	if pool == nil {
		return nil, nil // 已 Skip
	}
	return store.NewFriendPGRepo(pool, fixedNow), pool
}

func TestFriendPGRepo_UniquePendingConflict(t *testing.T) {
	repo, _ := newFriendPGRepo(t)
	if repo == nil {
		return
	}
	ctx := context.Background()

	r1 := &friend.Request{FromUserID: 1, ToUserID: 2, Message: "你好"}
	if err := repo.CreateRequest(ctx, r1); err != nil {
		t.Fatalf("首次 CreateRequest: %v", err)
	}
	if r1.ID <= 0 {
		t.Fatalf("应回填 ID: %+v", r1)
	}

	// 同方向再插一条 pending，必须被 uq_friend_requests_pending 拦截并映射为 CodeConflict。
	r2 := &friend.Request{FromUserID: 1, ToUserID: 2, Message: "再发"}
	if err := repo.CreateRequest(ctx, r2); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("同向重复 pending 应映射为 CodeConflict: %v", err)
	}

	// 并发同向 CreateRequest：只有一个成功，其余全是 CodeConflict。
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := repo.CreateRequest(ctx, &friend.Request{FromUserID: 10, ToUserID: 20})
			switch {
			case err == nil:
				ok.Add(1)
			case codeOf(err) == apperr.CodeConflict:
				conflict.Add(1)
			default:
				t.Errorf("意外错误: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 7 {
		t.Fatalf("并发 CreateRequest: ok=%d conflict=%d", ok.Load(), conflict.Load())
	}
}

func TestFriendPGRepo_AcceptAtomicityAndConcurrency(t *testing.T) {
	repo, pool := newFriendPGRepo(t)
	if repo == nil {
		return
	}
	ctx := context.Background()

	r := &friend.Request{FromUserID: 1, ToUserID: 2, Message: "加好友"}
	if err := repo.CreateRequest(ctx, r); err != nil {
		t.Fatal(err)
	}

	// 非收件人操作返回 NotFound。
	if _, err := repo.AcceptRequest(ctx, r.ID, 1, fixedNow()); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("发起人自己 Accept 应 NotFound: %v", err)
	}
	if _, err := repo.AcceptRequest(ctx, 999999, 2, fixedNow()); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("不存在申请应 NotFound: %v", err)
	}

	// 并发 Accept：只有一个成功，其余 CodeConflict。
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	at := fixedNow().Add(time.Minute)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.AcceptRequest(ctx, r.ID, 2, at)
			switch {
			case err == nil:
				ok.Add(1)
			case codeOf(err) == apperr.CodeConflict:
				conflict.Add(1)
			default:
				t.Errorf("意外错误: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 11 {
		t.Fatalf("并发 Accept: ok=%d conflict=%d", ok.Load(), conflict.Load())
	}

	// 独立证据：friendships 表里必须恰好有 (1,2) 与 (2,1) 两行。
	var cnt int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM friendships WHERE (user_id=1 AND friend_id=2) OR (user_id=2 AND friend_id=1)`).
		Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 2 {
		t.Fatalf("friendships 应有 2 行，实际 %d", cnt)
	}

	// 删好友应原子删掉两行。
	if err := repo.RemoveFriend(ctx, 1, 2); err != nil {
		t.Fatalf("RemoveFriend: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM friendships WHERE (user_id=1 AND friend_id=2) OR (user_id=2 AND friend_id=1)`).
		Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("RemoveFriend 后应剩 0 行，实际 %d", cnt)
	}
	if err := repo.RemoveFriend(ctx, 1, 2); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("再次 RemoveFriend 应 NotFound: %v", err)
	}
}

func TestFriendPGRepo_AcceptBlockedForbidden(t *testing.T) {
	repo, pool := newFriendPGRepo(t)
	if repo == nil {
		return
	}
	ctx := context.Background()

	r := &friend.Request{FromUserID: 1, ToUserID: 2}
	if err := repo.CreateRequest(ctx, r); err != nil {
		t.Fatal(err)
	}
	// 直接插一条 user_blocks 模拟「先发申请、绕过作废直接拉黑」的并发边界，验证 Accept 兜底拦截。
	if _, err := pool.Exec(ctx, `INSERT INTO user_blocks (user_id, blocked_id) VALUES (2, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AcceptRequest(ctx, r.ID, 2, fixedNow()); codeOf(err) != apperr.CodeForbidden {
		t.Fatalf("存在拉黑时 Accept 应 Forbidden: %v", err)
	}
}

func TestFriendPGRepo_RejectCancelAndBlock(t *testing.T) {
	repo, pool := newFriendPGRepo(t)
	if repo == nil {
		return
	}
	ctx := context.Background()
	now := fixedNow()

	// Reject / Cancel 归属与状态迁移。
	r1 := &friend.Request{FromUserID: 1, ToUserID: 2}
	if err := repo.CreateRequest(ctx, r1); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RejectRequest(ctx, r1.ID, 1, now); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("非收件人 Reject 应 NotFound: %v", err)
	}
	rej, err := repo.RejectRequest(ctx, r1.ID, 2, now)
	if err != nil || rej.Status != friend.StatusRejected {
		t.Fatalf("Reject: %+v err=%v", rej, err)
	}
	if _, err := repo.RejectRequest(ctx, r1.ID, 2, now); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("重复 Reject 应 Conflict: %v", err)
	}

	r2 := &friend.Request{FromUserID: 1, ToUserID: 2}
	if err := repo.CreateRequest(ctx, r2); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CancelRequest(ctx, r2.ID, 2, now); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("非发起人 Cancel 应 NotFound: %v", err)
	}
	can, err := repo.CancelRequest(ctx, r2.ID, 1, now)
	if err != nil || can.Status != friend.StatusCanceled {
		t.Fatalf("Cancel: %+v err=%v", can, err)
	}

	// Block 原子性：建好友 + 再制造一条反向 pending，然后 Block 应删好友、作废 pending、保留已拒绝的历史。
	r3 := &friend.Request{FromUserID: 3, ToUserID: 4}
	if err := repo.CreateRequest(ctx, r3); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AcceptRequest(ctx, r3.ID, 4, now); err != nil {
		t.Fatal(err)
	}
	rPend := &friend.Request{FromUserID: 4, ToUserID: 3}
	if err := repo.CreateRequest(ctx, rPend); err != nil {
		t.Fatal(err)
	}
	if err := repo.Block(ctx, 3, 4, now); err != nil {
		t.Fatalf("Block: %v", err)
	}
	// 幂等再 Block 一次。
	if err := repo.Block(ctx, 3, 4, now); err != nil {
		t.Fatalf("Block 幂等失败: %v", err)
	}
	if ok, _ := repo.AreFriends(ctx, 3, 4); ok {
		t.Fatal("Block 后不应还是好友")
	}
	if got, _ := repo.FindPending(ctx, 4, 3); got != nil {
		t.Fatal("Block 后 pending 应被作废")
	}
	if ok, _ := repo.IsBlocked(ctx, 4, 3); !ok {
		t.Fatal("任一方向拉黑 IsBlocked 应为 true")
	}
	var rPendStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM friend_requests WHERE id = $1`, rPend.ID).Scan(&rPendStatus); err != nil {
		t.Fatal(err)
	}
	if rPendStatus != string(friend.StatusCanceled) {
		t.Fatalf("pending 应被置 canceled，实际 %s", rPendStatus)
	}

	// Unblock 只删自己拉黑的方向，对方拉黑不删。
	if err := repo.Block(ctx, 4, 3, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.Unblock(ctx, 3, 4); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.IsBlocked(ctx, 3, 4); !ok {
		t.Fatal("对方拉黑还在，IsBlocked 仍应为 true")
	}
	if err := repo.Unblock(ctx, 4, 3); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.IsBlocked(ctx, 3, 4); ok {
		t.Fatal("双方都 Unblock 后应为 false")
	}
}

func TestFriendPGRepo_CursorPaginationSameTimestamp(t *testing.T) {
	repo, _ := newFriendPGRepo(t)
	if repo == nil {
		return
	}
	ctx := context.Background()
	same := fixedNow()

	for u := int64(2); u <= 6; u++ {
		req := &friend.Request{FromUserID: u, ToUserID: 1, CreatedAt: same, UpdatedAt: same}
		if err := repo.CreateRequest(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.AcceptRequest(ctx, req.ID, 1, same); err != nil {
			t.Fatal(err)
		}
		if err := repo.Block(ctx, 10, u, same); err != nil {
			t.Fatal(err)
		}
	}

	// ListRequests 翻页。
	var reqIDs []int64
	cur := friend.PageCursor{}
	for {
		page, err := repo.ListRequests(ctx, friend.RequestFilter{UserID: 1, Direction: friend.DirIncoming}, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, it := range page {
			reqIDs = append(reqIDs, it.ID)
		}
		last := page[len(page)-1]
		cur = friend.PageCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if len(reqIDs) != 5 {
		t.Fatalf("PG requests 应 5 条: %v", reqIDs)
	}
	for i := 1; i < len(reqIDs); i++ {
		if reqIDs[i] >= reqIDs[i-1] {
			t.Fatalf("PG requests 应按 id 严格倒序: %v", reqIDs)
		}
	}

	// ListFriends 翻页。
	var fids []int64
	cur = friend.PageCursor{}
	for {
		page, err := repo.ListFriends(ctx, 1, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, it := range page {
			fids = append(fids, it.FriendID)
		}
		last := page[len(page)-1]
		cur = friend.PageCursor{CreatedAt: last.CreatedAt, ID: last.FriendID}
	}
	if len(fids) != 5 || fids[0] != 6 || fids[4] != 2 {
		t.Fatalf("PG friends 应按 friend_id 倒序 [6..2]: %v", fids)
	}

	// ListBlocks 翻页。
	var bids []int64
	cur = friend.PageCursor{}
	for {
		page, err := repo.ListBlocks(ctx, 10, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, it := range page {
			bids = append(bids, it.BlockedID)
		}
		last := page[len(page)-1]
		cur = friend.PageCursor{CreatedAt: last.CreatedAt, ID: last.BlockedID}
	}
	if len(bids) != 5 || bids[0] != 6 || bids[4] != 2 {
		t.Fatalf("PG blocks 应按 blocked_id 倒序 [6..2]: %v", bids)
	}
}
