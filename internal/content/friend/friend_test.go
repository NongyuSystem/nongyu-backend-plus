package friend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/friend"
	"nongyu-backend-plus/internal/content/friend/store"
)

func init() { gin.SetMode(gin.TestMode) }

// stepClock 每次取时间前进 1 秒，让 created_at 严格递增，翻页断言可确定。
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

type fakeLimiter struct {
	allow bool
	err   error
	keys  []string
}

func (l *fakeLimiter) Allow(_ context.Context, key string) (bool, error) {
	l.keys = append(l.keys, key)
	if l.err != nil {
		return false, l.err
	}
	return l.allow, nil
}

type env struct {
	svc *friend.Service
	r   *gin.Engine
}

func newEnv(t *testing.T, lim friend.Limiter) *env {
	t.Helper()
	clk := &stepClock{t: time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)}
	repo := store.NewFriendMemoryRepo(clk.Now)
	svc := friend.New(friend.Options{
		Repo:  repo,
		Clock: clk,
		UserExists: func(_ context.Context, id int64) (bool, error) {
			return id >= 1 && id <= 50, nil
		},
		Limiter: lim,
	})
	r := gin.New()
	friend.Register(r, svc, func(c *gin.Context) (int64, bool) {
		id, err := strconv.ParseInt(c.GetHeader("X-Test-User"), 10, 64)
		return id, err == nil
	})
	return &env{svc: svc, r: r}
}

func (e *env) do(t *testing.T, method, path string, body any, uid int64) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if uid > 0 {
		req.Header.Set("X-Test-User", strconv.FormatInt(uid, 10))
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func codeOf(err error) apperr.Code {
	c, _ := apperr.CodeOf(err)
	return c
}

func mustSend(t *testing.T, e *env, from, to int64) *friend.SendResult {
	t.Helper()
	res, err := e.svc.SendRequest(context.Background(), from, to, "hi")
	if err != nil {
		t.Fatalf("SendRequest(%d->%d): %v", from, to, err)
	}
	return res
}

func TestSend_Validation(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	cases := []struct {
		name     string
		from, to int64
		msg      string
		want     apperr.Code
	}{
		{"非法用户", 0, 2, "", apperr.CodeValidationFailed},
		{"非法目标", 1, 0, "", apperr.CodeValidationFailed},
		{"自己", 1, 1, "", apperr.CodeSelfSendForbidden},
		{"不存在", 1, 999, "", apperr.CodeRecipientNotFound},
		{"附言超长(101 rune)", 1, 2, "", apperr.CodeValidationFailed},
	}
	cases[4].msg = ""
	for i := 0; i < 101; i++ {
		cases[4].msg += "字"
	}
	for _, c := range cases {
		_, err := e.svc.SendRequest(ctx, c.from, c.to, c.msg)
		if codeOf(err) != c.want {
			t.Errorf("%s: got %v want %s", c.name, err, c.want)
		}
	}
	// 100 个中文字符（300 字节）按 rune 计应放行。
	msg := ""
	for i := 0; i < 100; i++ {
		msg += "字"
	}
	if _, err := e.svc.SendRequest(ctx, 1, 2, msg); err != nil {
		t.Errorf("100 rune 应放行: %v", err)
	}
}

func TestSend_UserExistsNilOrErrorFailClosed(t *testing.T) {
	svc := friend.New(friend.Options{Repo: store.NewFriendMemoryRepo(nil)})
	_, err := svc.SendRequest(context.Background(), 1, 2, "")
	if codeOf(err) != apperr.CodeRecipientNotFound {
		t.Fatalf("nil UserExists 应 fail-closed: got %v", err)
	}

	dbErr := errors.New("db down")
	svcErr := friend.New(friend.Options{
		Repo: store.NewFriendMemoryRepo(nil),
		UserExists: func(context.Context, int64) (bool, error) {
			return false, dbErr
		},
	})
	if _, err := svcErr.SendRequest(context.Background(), 1, 2, ""); !errors.Is(err, dbErr) {
		t.Fatalf("UserExists 出错应透传错误: got %v", err)
	}
	if err := svcErr.Block(context.Background(), 1, 2); !errors.Is(err, dbErr) {
		t.Fatalf("Block UserExists 出错应透传错误: got %v", err)
	}
}

func TestSend_DuplicateAndAlreadyFriends(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	mustSend(t, e, 1, 2)
	if _, err := e.svc.SendRequest(ctx, 1, 2, ""); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("重复申请应 Conflict: %v", err)
	}
	// 2 同意后已是好友，再申请也 Conflict。
	reqs, _ := e.svc.ListRequests(ctx, 2, friend.DirIncoming, true, friend.PageCursor{}, 10)
	if _, err := e.svc.AcceptRequest(ctx, 2, reqs.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SendRequest(ctx, 2, 1, ""); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("已是好友应 Conflict: %v", err)
	}
}

func TestSend_ReverseAutoAccept(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	var events []friend.Event
	e.svc.SetHook(func(ev friend.Event) { events = append(events, ev) })

	first := mustSend(t, e, 1, 2)
	if first.AutoAccepted {
		t.Fatal("首次不应自动同意")
	}
	second := mustSend(t, e, 2, 1)
	if !second.AutoAccepted || second.Request.ID != first.Request.ID || second.Request.Status != friend.StatusAccepted {
		t.Fatalf("应自动同意原申请: %+v", second)
	}
	ok1, _ := e.svc.AreFriends(ctx, 1, 2)
	ok2, _ := e.svc.AreFriends(ctx, 2, 1)
	if !ok1 || !ok2 {
		t.Fatal("应互为好友")
	}
	if len(events) != 2 || events[0].Kind != friend.EventRequestSent || events[1].Kind != friend.EventRequestAccepted ||
		events[1].FromUserID != 1 || events[1].ToUserID != 2 {
		t.Fatalf("事件序列不对: %+v", events)
	}
}

func TestBlock_Semantics(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	// 建好友 + 一条反向 pending 不可能同时存在，改用：1-2 好友，1->3 pending（3->1 不能再发，会自动同意），
	// 故测试好友断开与 pending 作废分开做。
	r := mustSend(t, e, 1, 2)
	if _, err := e.svc.AcceptRequest(ctx, 2, r.Request.ID); err != nil {
		t.Fatal(err)
	}
	mustSend(t, e, 1, 3)
	if err := e.svc.Block(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	// 好友被删，双向不可见。
	for _, p := range [][2]int64{{1, 2}, {2, 1}} {
		if ok, _ := e.svc.AreFriends(ctx, p[0], p[1]); ok {
			t.Errorf("%v 拉黑后不应还是好友", p)
		}
		if ok, _ := e.svc.CanInteract(ctx, p[0], p[1]); ok {
			t.Errorf("%v 不应可互动", p)
		}
	}
	// 任一方向拉黑都不能申请，提示统一。
	for _, p := range [][2]int64{{1, 2}, {2, 1}} {
		_, err := e.svc.SendRequest(ctx, p[0], p[1], "")
		if codeOf(err) != apperr.CodeForbidden {
			t.Errorf("%v 拉黑后申请应 Forbidden: %v", p, err)
		}
	}
	// 幂等。
	if err := e.svc.Block(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	// 拉黑：3->1 后，1->3 的 pending 被作废。
	if err := e.svc.Block(ctx, 3, 1); err != nil {
		t.Fatal(err)
	}
	out, _ := e.svc.ListRequests(ctx, 3, friend.DirIncoming, true, friend.PageCursor{}, 10)
	if len(out.Items) != 0 {
		t.Fatalf("pending 应被作废: %+v", out.Items)
	}
	all, _ := e.svc.ListRequests(ctx, 3, friend.DirIncoming, false, friend.PageCursor{}, 10)
	if len(all.Items) != 1 || all.Items[0].Status != friend.StatusCanceled {
		t.Fatalf("应为 canceled: %+v", all.Items)
	}
	// 取消拉黑幂等，且只解自己那一向。
	if err := e.svc.Unblock(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Unblock(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Unblock(ctx, 5, 6); err != nil {
		t.Fatal(err)
	}
	// 自拉黑 / 不存在 / 非法 id。
	if codeOf(e.svc.Block(ctx, 1, 1)) != apperr.CodeSelfSendForbidden {
		t.Error("自拉黑应 SelfSendForbidden")
	}
	if codeOf(e.svc.Block(ctx, 1, 999)) != apperr.CodeRecipientNotFound {
		t.Error("拉黑不存在用户应 RecipientNotFound")
	}
	if codeOf(e.svc.Block(ctx, 1, 0)) != apperr.CodeValidationFailed {
		t.Error("非法 targetID 应 ValidationFailed")
	}
	if codeOf(e.svc.Unblock(ctx, 1, 0)) != apperr.CodeValidationFailed {
		t.Error("Unblock 非法 targetID 应 ValidationFailed")
	}
}

func TestAccept_BlockedAfterRequest(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	r := mustSend(t, e, 1, 2)
	// 绕过 Block 的作废逻辑不可能；但 Block 再 Unblock 后新申请或 Block 作废的旧申请不能 accept。
	_ = e.svc.Block(ctx, 1, 2)
	_ = e.svc.Unblock(ctx, 1, 2)
	if _, err := e.svc.AcceptRequest(ctx, 2, r.Request.ID); codeOf(err) != apperr.CodeConflict {
		t.Fatalf("已作废申请应 Conflict: %v", err)
	}
}

func TestAcceptRejectCancel_Ownership(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	r := mustSend(t, e, 1, 2)
	id := r.Request.ID
	// 非收件人（含发起人自己）accept 报 404。
	for _, u := range []int64{1, 3} {
		if _, err := e.svc.AcceptRequest(ctx, u, id); codeOf(err) != apperr.CodeNotFound {
			t.Errorf("用户 %d accept 应 NotFound: %v", u, err)
		}
		if _, err := e.svc.RejectRequest(ctx, u, id); codeOf(err) != apperr.CodeNotFound {
			t.Errorf("用户 %d reject 应 NotFound: %v", u, err)
		}
	}
	if _, err := e.svc.AcceptRequest(ctx, 2, 9999); codeOf(err) != apperr.CodeNotFound {
		t.Errorf("不存在应 NotFound: %v", err)
	}
	if _, err := e.svc.AcceptRequest(ctx, 2, 0); codeOf(err) != apperr.CodeValidationFailed {
		t.Errorf("非法 id 应 ValidationFailed: %v", err)
	}
	// 只有发起人能撤回。
	if _, err := e.svc.CancelRequest(ctx, 2, id); codeOf(err) != apperr.CodeNotFound {
		t.Errorf("收件人撤回应 NotFound: %v", err)
	}
	if _, err := e.svc.AcceptRequest(ctx, 2, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AcceptRequest(ctx, 2, id); codeOf(err) != apperr.CodeConflict {
		t.Errorf("重复 accept 应 Conflict: %v", err)
	}
	if _, err := e.svc.RejectRequest(ctx, 2, id); codeOf(err) != apperr.CodeConflict {
		t.Errorf("已同意再 reject 应 Conflict: %v", err)
	}
	if _, err := e.svc.CancelRequest(ctx, 1, id); codeOf(err) != apperr.CodeConflict {
		t.Errorf("已同意再撤回应 Conflict: %v", err)
	}
	// reject / cancel 正常流，之后可重新申请。
	r2 := mustSend(t, e, 3, 4)
	if _, err := e.svc.RejectRequest(ctx, 4, r2.Request.ID); err != nil {
		t.Fatal(err)
	}
	r3 := mustSend(t, e, 3, 4)
	if _, err := e.svc.CancelRequest(ctx, 3, r3.Request.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveFriend(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	r := mustSend(t, e, 1, 2)
	_, _ = e.svc.AcceptRequest(ctx, 2, r.Request.ID)
	if err := e.svc.RemoveFriend(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.svc.AreFriends(ctx, 1, 2); ok {
		t.Fatal("两行都应删除")
	}
	if err := e.svc.RemoveFriend(ctx, 2, 1); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("非好友应 NotFound: %v", err)
	}
	if err := e.svc.RemoveFriend(ctx, 1, 1); codeOf(err) != apperr.CodeNotFound {
		t.Fatalf("自己删自己应 NotFound: %v", err)
	}
	if err := e.svc.RemoveFriend(ctx, 1, 0); codeOf(err) != apperr.CodeValidationFailed {
		t.Fatalf("非法 id 应 ValidationFailed: %v", err)
	}
}

func TestPagination_NoGapNoDup(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	// 7 个人向 1 发申请并被同意 → 1 有 7 个好友；再 7 个 pending 到 1。
	for u := int64(2); u <= 8; u++ {
		r := mustSend(t, e, u, 1)
		if _, err := e.svc.AcceptRequest(ctx, 1, r.Request.ID); err != nil {
			t.Fatal(err)
		}
	}
	for u := int64(10); u <= 16; u++ {
		mustSend(t, e, u, 1)
	}
	var friends []int64
	cur := friend.PageCursor{}
	for pages := 0; pages < 10; pages++ {
		res, err := e.svc.ListFriends(ctx, 1, cur, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range res.Items {
			friends = append(friends, f.FriendID)
		}
		if res.Next == nil {
			break
		}
		cur = *res.Next
	}
	if len(friends) != 7 {
		t.Fatalf("好友应 7 个不重不漏: %v", friends)
	}
	seen := map[int64]bool{}
	for _, f := range friends {
		if seen[f] {
			t.Fatalf("重复: %v", friends)
		}
		seen[f] = true
	}
	// 请求列表走 HTTP 翻页。
	var ids []float64
	next := ""
	for i := 0; i < 10; i++ {
		path := "/friends/requests?direction=incoming&limit=3"
		if next != "" {
			path += "&cursor=" + next
		}
		code, body := e.do(t, "GET", path, nil, 1)
		if code != 200 {
			t.Fatalf("code=%d %v", code, body)
		}
		for _, it := range body["items"].([]any) {
			ids = append(ids, it.(map[string]any)["id"].(float64))
		}
		n, _ := body["next"].(string)
		if n == "" {
			break
		}
		next = n
	}
	if len(ids) != 14 {
		t.Fatalf("申请应 14 条: %v", ids)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] >= ids[i-1] {
			t.Fatalf("应倒序且无重复: %v", ids)
		}
	}
	// 只看 pending：7 条。
	code, body := e.do(t, "GET", "/friends/requests?direction=incoming&status=pending&limit=100", nil, 1)
	if code != 200 || len(body["items"].([]any)) != 7 {
		t.Fatalf("pending 应 7 条: %d %v", code, body)
	}
}

func TestList_LimitDefaultsAndClamp(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	// 构造 25 个好友 + 25 个拉黑，验证默认 limit=20 与上限 limit=100。
	for u := int64(2); u <= 26; u++ {
		r := mustSend(t, e, u, 1)
		if _, err := e.svc.AcceptRequest(ctx, 1, r.Request.ID); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.Block(ctx, 2, u+20); err != nil {
			t.Fatal(err)
		}
	}
	resF, err := e.svc.ListFriends(ctx, 1, friend.PageCursor{}, 0)
	if err != nil || len(resF.Items) != friend.DefaultPageSize || resF.Next == nil {
		t.Fatalf("默认页大小应为 %d: len=%d next=%v err=%v", friend.DefaultPageSize, len(resF.Items), resF.Next, err)
	}
	resFAll, err := e.svc.ListFriends(ctx, 1, friend.PageCursor{}, 500)
	if err != nil || len(resFAll.Items) != 25 || resFAll.Next != nil {
		t.Fatalf("limit=500 截断到 100 后应全出 25 条且无 next: len=%d next=%v err=%v", len(resFAll.Items), resFAll.Next, err)
	}
	resB, err := e.svc.ListBlocks(ctx, 2, friend.PageCursor{}, 0)
	if err != nil || len(resB.Items) != friend.DefaultPageSize || resB.Next == nil {
		t.Fatalf("黑名单默认页大小应为 %d: len=%d next=%v err=%v", friend.DefaultPageSize, len(resB.Items), resB.Next, err)
	}
}

func TestConcurrentAccept_OnlyOneWins(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	r := mustSend(t, e, 1, 2)
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.AcceptRequest(ctx, 2, r.Request.ID)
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
	if ok.Load() != 1 || conflict.Load() != 19 {
		t.Fatalf("ok=%d conflict=%d", ok.Load(), conflict.Load())
	}
}

func TestHook_FireAndPanicIsolation(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	var got []friend.Event
	e.svc.SetHook(func(ev friend.Event) {
		got = append(got, ev)
		panic("boom")
	})
	r, err := e.svc.SendRequest(ctx, 1, 2, "你好")
	if err != nil {
		t.Fatalf("hook panic 不应影响主流程: %v", err)
	}
	if _, err := e.svc.AcceptRequest(ctx, 2, r.Request.ID); err != nil {
		t.Fatalf("hook panic 不应影响主流程: %v", err)
	}
	if len(got) != 2 || got[0].Kind != friend.EventRequestSent || got[0].Message != "你好" ||
		got[1].Kind != friend.EventRequestAccepted || got[1].RequestID != r.Request.ID {
		t.Fatalf("事件不对: %+v", got)
	}
	// 失败的操作不触发 hook。
	got = nil
	_, _ = e.svc.SendRequest(ctx, 1, 1, "")
	if len(got) != 0 {
		t.Fatalf("失败不应触发 hook: %+v", got)
	}
}

func TestLimiter(t *testing.T) {
	lim := &fakeLimiter{allow: false}
	e := newEnv(t, lim)
	_, err := e.svc.SendRequest(context.Background(), 1, 2, "")
	if codeOf(err) != apperr.CodeRateLimited {
		t.Fatalf("got %v", err)
	}
	if len(lim.keys) != 1 || lim.keys[0] != "friend:req:1" {
		t.Fatalf("key=%v", lim.keys)
	}
	// 非法请求不消耗配额。
	lim.keys = nil
	_, _ = e.svc.SendRequest(context.Background(), 1, 1, "")
	if len(lim.keys) != 0 {
		t.Fatal("非法请求不应触发限频")
	}
	// 限流后端报错时 fail-closed。
	limErr := errors.New("redis down")
	lim.err = limErr
	if _, err := e.svc.SendRequest(context.Background(), 1, 2, ""); !errors.Is(err, limErr) {
		t.Fatalf("限流报错应透传: got %v", err)
	}
}

func TestCanInteract(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	if ok, _ := e.svc.CanInteract(ctx, 1, 2); ok {
		t.Fatal("陌生人不可互动")
	}
	r := mustSend(t, e, 1, 2)
	_, _ = e.svc.AcceptRequest(ctx, 2, r.Request.ID)
	if ok, err := e.svc.CanInteract(ctx, 1, 2); err != nil || !ok {
		t.Fatalf("好友应可互动: %v %v", ok, err)
	}
	if ok, _ := e.svc.CanInteract(ctx, 1, 1); ok {
		t.Fatal("自己对自己不可互动")
	}
	if ok, _ := e.svc.AreFriends(ctx, 0, 1); ok {
		t.Fatal("非法 id 不应为好友")
	}
}

// ---------- HTTP ----------

func TestHTTP_Unauthorized(t *testing.T) {
	e := newEnv(t, nil)
	for _, c := range []struct{ m, p string }{
		{"POST", "/friends/requests"}, {"GET", "/friends/requests?direction=incoming"},
		{"POST", "/friends/requests/1/accept"}, {"POST", "/friends/requests/1/reject"},
		{"DELETE", "/friends/requests/1"}, {"GET", "/friends"}, {"DELETE", "/friends/2"},
		{"GET", "/friends/blocks"}, {"PUT", "/friends/blocks/2"}, {"DELETE", "/friends/blocks/2"},
	} {
		code, body := e.do(t, c.m, c.p, map[string]any{}, 0)
		if code != http.StatusUnauthorized {
			t.Errorf("%s %s: code=%d body=%v", c.m, c.p, code, body)
		}
	}
}

func TestHTTP_RouteMatching(t *testing.T) {
	// 构造 engine 本身不 panic（同 method 下静态段与 :userId 并存）。
	e := newEnv(t, nil)
	// 准备：1-2 好友，1 拉黑 3，1 向 4 发申请。
	_, b := e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 2, "message": "x"}, 1)
	id := int64(b["data"].(map[string]any)["id"].(float64))
	if code, _ := e.do(t, "POST", fmt.Sprintf("/friends/requests/%d/accept", id), nil, 2); code != 200 {
		t.Fatalf("accept code=%d", code)
	}
	if code, _ := e.do(t, "PUT", "/friends/blocks/3", nil, 1); code != 200 {
		t.Fatalf("block code=%d", code)
	}
	code, body := e.do(t, "GET", "/friends/blocks", nil, 1)
	items := body["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["userId"].(float64) != 3 {
		t.Fatalf("blocks: %d %v", code, body)
	}
	// DELETE /friends/:userId 命中删好友，而不是 blocks / requests。
	if code, _ := e.do(t, "DELETE", "/friends/2", nil, 1); code != 200 {
		t.Fatalf("remove friend code=%d", code)
	}
	if code, body := e.do(t, "DELETE", "/friends/2", nil, 1); code != 404 {
		t.Fatalf("二次删好友应 404: %d %v", code, body)
	}
	// DELETE /friends/blocks/:userId 取消拉黑，不是删好友。
	if code, _ := e.do(t, "DELETE", "/friends/blocks/3", nil, 1); code != 200 {
		t.Fatalf("unblock code=%d", code)
	}
	// DELETE /friends/requests/:id 撤回。
	_, b = e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 4}, 1)
	rid := int64(b["data"].(map[string]any)["id"].(float64))
	code, body = e.do(t, "DELETE", fmt.Sprintf("/friends/requests/%d", rid), nil, 1)
	if code != 200 || body["data"].(map[string]any)["status"] != "canceled" {
		t.Fatalf("cancel: %d %v", code, body)
	}
	// POST /friends/requests/:id/reject 拒绝。
	_, b = e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 5}, 1)
	rid2 := int64(b["data"].(map[string]any)["id"].(float64))
	code, body = e.do(t, "POST", fmt.Sprintf("/friends/requests/%d/reject", rid2), nil, 5)
	if code != 200 || body["data"].(map[string]any)["status"] != "rejected" {
		t.Fatalf("reject: %d %v", code, body)
	}
	// GET /friends 列表。
	if code, _ := e.do(t, "GET", "/friends", nil, 1); code != 200 {
		t.Fatalf("list friends code=%d", code)
	}
}

func TestHTTP_SendAndAutoAccept(t *testing.T) {
	e := newEnv(t, nil)
	code, body := e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 2, "message": "hi"}, 1)
	if code != 201 || body["autoAccepted"] != false {
		t.Fatalf("%d %v", code, body)
	}
	d := body["data"].(map[string]any)
	for _, k := range []string{"id", "fromUserId", "toUserId", "message", "status", "createdAt", "updatedAt"} {
		if _, ok := d[k]; !ok {
			t.Errorf("视图缺字段 %s", k)
		}
	}
	code, body = e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 1}, 2)
	if code != 200 || body["autoAccepted"] != true || body["data"].(map[string]any)["status"] != "accepted" {
		t.Fatalf("%d %v", code, body)
	}
	// 错误映射。
	if code, _ := e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 2}, 1); code != 409 {
		t.Errorf("已是好友应 409: %d", code)
	}
	if code, _ := e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 999}, 1); code != 404 && code != 400 {
		t.Errorf("不存在用户 code=%d", code)
	}
	if code, _ := e.do(t, "GET", "/friends/requests", nil, 1); code != 400 {
		t.Errorf("缺 direction 应 400: %d", code)
	}
	if code, _ := e.do(t, "GET", "/friends/requests?direction=incoming&status=accepted", nil, 1); code != 400 {
		t.Errorf("status 仅支持 pending: %d", code)
	}
	if code, _ := e.do(t, "GET", "/friends?cursor=@@@", nil, 1); code != 400 {
		t.Errorf("坏游标应 400: %d", code)
	}
	if code, _ := e.do(t, "GET", "/friends?limit=0", nil, 1); code != 400 {
		t.Errorf("坏 limit 应 400: %d", code)
	}
	if code, _ := e.do(t, "POST", "/friends/requests/abc/accept", nil, 1); code != 400 {
		t.Errorf("坏 id 应 400: %d", code)
	}
}

func TestHTTP_NonRecipientAccept404_DuplicateAccept409(t *testing.T) {
	e := newEnv(t, nil)
	_, b := e.do(t, "POST", "/friends/requests", map[string]any{"toUserId": 2}, 1)
	id := int64(b["data"].(map[string]any)["id"].(float64))
	p := fmt.Sprintf("/friends/requests/%d/accept", id)
	if code, _ := e.do(t, "POST", p, nil, 3); code != 404 {
		t.Errorf("非收件人应 404: %d", code)
	}
	if code, _ := e.do(t, "POST", p, nil, 2); code != 200 {
		t.Errorf("code=%d", code)
	}
	if code, _ := e.do(t, "POST", p, nil, 2); code != 409 {
		t.Errorf("重复 accept 应 409: %d", code)
	}
}

func TestNew_PanicsWithoutRepo(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("应 panic")
		}
	}()
	friend.New(friend.Options{})
}

func TestRegister_PanicsWithoutUserIDOf(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("应 panic")
		}
	}()
	svc := friend.New(friend.Options{Repo: store.NewFriendMemoryRepo(nil)})
	friend.Register(gin.New(), svc, nil)
}
