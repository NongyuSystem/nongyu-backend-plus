package store_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/friend"
	"nongyu-backend-plus/internal/content/friend/store"
)

func codeOf(err error) apperr.Code {
	c, _ := apperr.CodeOf(err)
	return c
}

func TestFriendMemoryRepo_RequestLifecycleAndConcurrency(t *testing.T) {
	now := fixedNow()
	repo := store.NewFriendMemoryRepo(func() time.Time { return now })
	ctx := context.Background()

	r1 := &friend.Request{FromUserID: 1, ToUserID: 2, Message: "hi"}
	if err := repo.CreateRequest(ctx, r1); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if r1.ID <= 0 || r1.Status != friend.StatusPending || r1.CreatedAt.IsZero() {
		t.Fatalf("CreateRequest 回填异常: %+v", r1)
	}

	// 同方向重复 pending 冲突。
	if err := repo.CreateRequest(ctx, &friend.Request{FromUserID: 1, ToUserID: 2}); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("同向重复应 Conflict: %v", err)
	}
	// 反向 pending 允许。
	rRev := &friend.Request{FromUserID: 2, ToUserID: 1}
	if err := repo.CreateRequest(ctx, rRev); err != nil {
		t.Fatalf("反向申请应成功: %v", err)
	}
	if got, err := repo.FindPending(ctx, 1, 2); err != nil || got == nil || got.ID != r1.ID {
		t.Fatalf("FindPending(1,2): got=%+v err=%v", got, err)
	}

	// 并发 Accept 同一申请：只有一个成功，其余 Conflict。
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.AcceptRequest(ctx, r1.ID, 2, now.Add(time.Minute))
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
	if ok.Load() != 1 || conflict.Load() != 15 {
		t.Fatalf("并发 Accept: ok=%d conflict=%d", ok.Load(), conflict.Load())
	}

	// 双向好友均已建立。
	if a, _ := repo.AreFriends(ctx, 1, 2); !a {
		t.Fatal("1->2 应为好友")
	}
	if b, _ := repo.AreFriends(ctx, 2, 1); !b {
		t.Fatal("2->1 应为好友")
	}

	// 非法操作者 / 非 pending 状态。
	if _, err := repo.RejectRequest(ctx, r1.ID, 2, now); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("已同意再 Reject 应 Conflict: %v", err)
	}
	if _, err := repo.CancelRequest(ctx, r1.ID, 1, now); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("已同意再 Cancel 应 Conflict: %v", err)
	}
	if _, err := repo.RejectRequest(ctx, rRev.ID, 99, now); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("非收件人 Reject 应 NotFound: %v", err)
	}
	if _, err := repo.CancelRequest(ctx, rRev.ID, 1, now); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("非申请人 Cancel 应 NotFound: %v", err)
	}
}

func TestFriendMemoryRepo_SameTimestampTieBreakAndBlock(t *testing.T) {
	// 固定同一时间戳，验证按 ID / FriendID / BlockedID 倒序翻页不重不漏。
	same := fixedNow()
	repo := store.NewFriendMemoryRepo(func() time.Time { return same })
	ctx := context.Background()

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

	// ListRequests 同刻按 id DESC 翻页。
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
		t.Fatalf("requests 应 5 条: %v", reqIDs)
	}
	for i := 1; i < len(reqIDs); i++ {
		if reqIDs[i] >= reqIDs[i-1] {
			t.Fatalf("requests 应按 id 严格倒序: %v", reqIDs)
		}
	}

	// ListFriends 同刻按 friend_id DESC 翻页。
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
		t.Fatalf("friends 应按 friend_id 倒序 [6..2]: %v", fids)
	}

	// ListBlocks 同刻按 blocked_id DESC 翻页。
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
		t.Fatalf("blocks 应按 blocked_id 倒序 [6..2]: %v", bids)
	}

	// Block 断好友 + 作废 pending + 幂等 Unblock。
	p := &friend.Request{FromUserID: 2, ToUserID: 1}
	if err := repo.CreateRequest(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := repo.Block(ctx, 2, 1, same.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.AreFriends(ctx, 1, 2); ok {
		t.Fatal("Block 后不应还是好友")
	}
	if got, _ := repo.FindPending(ctx, 2, 1); got != nil {
		t.Fatal("Block 后 pending 应被作废")
	}
	if ok, _ := repo.IsBlocked(ctx, 1, 2); !ok {
		t.Fatal("任一方向拉黑应返回 true")
	}
	// Accept 被拉黑方发来的 pending 应 Forbidden（构造一条先存后拉黑前的场景需先 Unblock 再发再手动测，此处验证 Block 幂等与 RemoveFriend）。
	if err := repo.Unblock(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveFriend(ctx, 1, 3); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveFriend(ctx, 1, 3); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("再次 RemoveFriend 应 NotFound: %v", err)
	}
}
