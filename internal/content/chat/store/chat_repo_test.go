package store_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/content/chat/store"
	"nongyu-backend-plus/internal/pagination"
)

type steppingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *steppingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func TestChatMemoryRepo_ContractAndConcurrency(t *testing.T) {
	clk := &steppingClock{t: fixedNow()}
	repo := store.NewChatMemoryRepo(clk.now)
	runRepoContractTests(t, repo)
	runRepoConcurrencyTests(t, repo)
}

func TestChatPGRepo_ContractAndConcurrency(t *testing.T) {
	pool := newPGTestPool(t)
	if pool == nil {
		return
	}
	clk := &steppingClock{t: fixedNow()}
	repo := store.NewChatPGRepo(pool, clk.now)
	runRepoContractTests(t, repo)
	runRepoConcurrencyTests(t, repo)
}

func runRepoContractTests(t *testing.T, repo chat.Repo) {
	t.Helper()
	ctx := context.Background()

	// 1. Direct conversation idempotency
	d1, created, err := repo.GetOrCreateDirect(ctx, 10, 20)
	if err != nil || !created {
		t.Fatalf("首次 GetOrCreateDirect 失败: created=%v err=%v", created, err)
	}
	d2, created2, err := repo.GetOrCreateDirect(ctx, 20, 10)
	if err != nil || created2 || d2.ID != d1.ID {
		t.Fatalf("二次 GetOrCreateDirect 应幂等: d1=%d d2=%+v created=%v err=%v", d1.ID, d2, created2, err)
	}

	// 2. AppendMessage, ClientMsgID idempotency, sender read seq advancement
	m1, mCreated, err := repo.AppendMessage(ctx, chat.AppendInput{
		ConversationID: d1.ID, SenderID: 10, Kind: chat.KindText, Body: "hello", ClientMsgID: "k1",
	})
	if err != nil || !mCreated || m1.Seq != 1 {
		t.Fatalf("AppendMessage 1 失败: %+v created=%v err=%v", m1, mCreated, err)
	}
	m1Dup, mCreatedDup, err := repo.AppendMessage(ctx, chat.AppendInput{
		ConversationID: d1.ID, SenderID: 10, Kind: chat.KindText, Body: "hello", ClientMsgID: "k1",
	})
	if err != nil || mCreatedDup || m1Dup.ID != m1.ID || m1Dup.Seq != 1 {
		t.Fatalf("ClientMsgID 幂等失败: %+v created=%v err=%v", m1Dup, mCreatedDup, err)
	}
	m2, _, err := repo.AppendMessage(ctx, chat.AppendInput{
		ConversationID: d1.ID, SenderID: 20, Kind: chat.KindText, Body: "world",
	})
	if err != nil || m2.Seq != 2 {
		t.Fatalf("AppendMessage 2 失败: %+v err=%v", m2, err)
	}

	// UnreadTotal for user 10 (last_seq=2, last_read_seq=1 => 1)
	unread10, err := repo.UnreadTotal(ctx, 10)
	if err != nil || unread10 != 1 {
		t.Fatalf("user 10 未读应为 1，实际 %d err=%v", unread10, err)
	}

	// AdvanceRead clamped to last_seq=2 and monotonic
	cur, adv, err := repo.AdvanceRead(ctx, d1.ID, 10, 99)
	if err != nil || !adv || cur != 2 {
		t.Fatalf("AdvanceRead 失败: cur=%d adv=%v err=%v", cur, adv, err)
	}
	cur2, adv2, err := repo.AdvanceRead(ctx, d1.ID, 10, 1)
	if err != nil || adv2 || cur2 != 2 {
		t.Fatalf("AdvanceRead 不应回退: cur=%d adv=%v err=%v", cur2, adv2, err)
	}

	// MessagesBefore (desc) & MessagesAfter (asc)
	before, err := repo.MessagesBefore(ctx, d1.ID, 0, 10)
	if err != nil || len(before) != 2 || before[0].Seq != 2 || before[1].Seq != 1 {
		t.Fatalf("MessagesBefore 异常: %+v err=%v", before, err)
	}
	after, err := repo.MessagesAfter(ctx, d1.ID, 1, 10)
	if err != nil || len(after) != 1 || after[0].Seq != 2 {
		t.Fatalf("MessagesAfter 异常: %+v err=%v", after, err)
	}

	// 3. Group, AddMembers, RemoveMember & owner transfer
	g, err := repo.CreateGroup(ctx, 10, "群", []int64{20, 30})
	if err != nil {
		t.Fatalf("CreateGroup 失败: %v", err)
	}
	added, err := repo.AddMembers(ctx, g.ID, []int64{30, 40}, 4)
	if err != nil || len(added) != 1 || added[0] != 40 {
		t.Fatalf("AddMembers 失败: added=%v err=%v", added, err)
	}
	_, err = repo.AddMembers(ctx, g.ID, []int64{50}, 4)
	if code, ok := apperr.CodeOf(err); !ok || code != apperr.CodeValidationFailed {
		t.Fatalf("超上限应返回 CodeValidationFailed，实际 %v", err)
	}

	newOwner, err := repo.RemoveMember(ctx, g.ID, 10)
	if err != nil || newOwner != 20 {
		t.Fatalf("owner 退出应转给 20，实际 %d err=%v", newOwner, err)
	}

	// ListConversations cursor pagination
	page1, err := repo.ListConversations(ctx, 20, pagination.Cursor{}, 1)
	if err != nil || len(page1) != 1 {
		t.Fatalf("ListConversations 第 1 页失败: %+v err=%v", page1, err)
	}
	c := pagination.Cursor{Time: page1[0].LastMessageAt, ID: page1[0].ID}
	page2, err := repo.ListConversations(ctx, 20, c, 1)
	if err != nil || len(page2) != 1 || page2[0].ID == page1[0].ID {
		t.Fatalf("ListConversations 第 2 页失败: %+v err=%v", page2, err)
	}
}

func runRepoConcurrencyTests(t *testing.T, repo chat.Repo) {
	t.Helper()
	ctx := context.Background()

	// Concurrent GetOrCreateDirect
	const goroutines = 8
	var createdCount atomic.Int64
	var convID atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a, b := int64(101), int64(102)
			if i%2 == 1 {
				a, b = b, a
			}
			c, cr, err := repo.GetOrCreateDirect(ctx, a, b)
			if err != nil {
				t.Errorf("并发 GetOrCreateDirect 失败: %v", err)
				return
			}
			if cr {
				createdCount.Add(1)
			}
			convID.Store(c.ID)
		}(i)
	}
	wg.Wait()
	if createdCount.Load() != 1 {
		t.Fatalf("并发单聊只能有 1 次 created=true，实际 %d", createdCount.Load())
	}

	// Concurrent AppendMessage -> unique contiguous seq 1..N
	cid := convID.Load()
	const msgN = 20
	wg = sync.WaitGroup{}
	for i := 0; i < msgN; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := repo.AppendMessage(ctx, chat.AppendInput{
				ConversationID: cid, SenderID: 101, Kind: chat.KindText, Body: fmt.Sprintf("p-%d", i),
			}); err != nil {
				t.Errorf("并发 AppendMessage 失败: %v", err)
			}
		}(i)
	}
	wg.Wait()

	msgs, err := repo.MessagesAfter(ctx, cid, 0, msgN+10)
	if err != nil || len(msgs) != msgN {
		t.Fatalf("并发消息总数应为 %d，实际 %d err=%v", msgN, len(msgs), err)
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("seq 应严格连续 1..%d，实际 index %d 为 %d", msgN, i, m.Seq)
		}
	}

	// Concurrent AppendMessage with same ClientMsgID -> only 1 created, seq == msgN+1
	var dupCreated atomic.Int64
	wg = sync.WaitGroup{}
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cr, err := repo.AppendMessage(ctx, chat.AppendInput{
				ConversationID: cid, SenderID: 101, Kind: chat.KindText, Body: "idem", ClientMsgID: "same-cid",
			})
			if err != nil {
				t.Errorf("并发幂等 AppendMessage 失败: %v", err)
				return
			}
			if cr {
				dupCreated.Add(1)
			}
		}()
	}
	wg.Wait()
	if dupCreated.Load() != 1 {
		t.Fatalf("并发同 ClientMsgID 只能创建 1 次，实际 %d", dupCreated.Load())
	}
	conv, err := repo.GetConversation(ctx, cid)
	if err != nil || conv.LastSeq != msgN+1 {
		t.Fatalf("重复 ClientMsgID 不应消耗 seq，期望 %d 实际 %+v err=%v", msgN+1, conv, err)
	}
}
