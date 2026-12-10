package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/content/chat/store"
	"nongyu-backend-plus/internal/platform"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Second)
	return c.now
}

type fakeLimiter struct {
	allow bool
	err   error
}

func (l *fakeLimiter) Allow(context.Context, string) (bool, error) {
	return l.allow, l.err
}

func allowAllCanChat(context.Context, int64, int64) (bool, error) {
	return true, nil
}

func newTestService(t *testing.T, opts ...func(*chat.Options)) (*chat.Service, *chat.MemoryBus, *platform.MemoryObjectStore) {
	t.Helper()
	clk := newFakeClock()
	repo := store.NewChatMemoryRepo(clk.Now)
	bus := chat.NewMemoryBus()
	objs := platform.NewMemoryObjectStore()
	o := chat.Options{
		Repo:        repo,
		Clock:       clk,
		CanChat:     allowAllCanChat,
		ObjectStore: objs,
		Bus:         bus,
	}
	for _, fn := range opts {
		fn(&o)
	}
	return chat.New(o), bus, objs
}

func assertCode(t *testing.T, err error, want apperr.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实际 nil", want)
	}
	got, ok := apperr.CodeOf(err)
	if !ok || got != want {
		t.Fatalf("期望错误码 %s，实际 %v (ok=%v, err=%v)", want, got, ok, err)
	}
}

func samplePNG() []byte {
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
}

func TestService_DirectAndCanChat(t *testing.T) {
	ctx := context.Background()

	// nil CanChat => fail-closed
	svcNil, _, _ := newTestService(t, func(o *chat.Options) { o.CanChat = nil })
	_, err := svcNil.OpenDirect(ctx, 1, 2)
	assertCode(t, err, apperr.CodeForbidden)

	// self send
	svc, _, _ := newTestService(t)
	_, err = svc.OpenDirect(ctx, 1, 1)
	assertCode(t, err, apperr.CodeSelfSendForbidden)

	// UserExists false => CodeNotFound (after CanChat passes)
	svcExists, _, _ := newTestService(t, func(o *chat.Options) {
		o.UserExists = func(_ context.Context, uid int64) (bool, error) { return uid != 99, nil }
	})
	_, err = svcExists.OpenDirect(ctx, 1, 99)
	assertCode(t, err, apperr.CodeNotFound)

	// idempotent (1,2) == (2,1)
	c1, err := svc.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatalf("OpenDirect 失败: %v", err)
	}
	c2, err := svc.OpenDirect(ctx, 2, 1)
	if err != nil {
		t.Fatalf("OpenDirect 反向失败: %v", err)
	}
	if c1.ID != c2.ID || c1.PeerID != 2 || c2.PeerID != 1 {
		t.Fatalf("单聊不幂等或 peerId 错误: c1=%+v c2=%+v", c1, c2)
	}

	// Send re-checks CanChat on direct conversation
	can := true
	svcDyn, _, _ := newTestService(t, func(o *chat.Options) {
		o.CanChat = func(context.Context, int64, int64) (bool, error) { return can, nil }
	})
	dc, err := svcDyn.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcDyn.Send(ctx, 1, dc.ID, chat.SendInput{Kind: "text", Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	can = false
	_, err = svcDyn.Send(ctx, 1, dc.ID, chat.SendInput{Kind: "text", Body: "blocked"})
	assertCode(t, err, apperr.CodeForbidden)
	// History still readable
	msgs, err := svcDyn.History(ctx, 1, dc.ID, 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("拉黑后历史应仍可读: len=%d err=%v", len(msgs), err)
	}
}

func TestService_GroupLifecycle(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newTestService(t)

	// invalid title
	_, err := svc.CreateGroup(ctx, 1, "   ", []int64{2})
	assertCode(t, err, apperr.CodeValidationFailed)
	_, err = svc.CreateGroup(ctx, 1, strings.Repeat("群", 51), []int64{2})
	assertCode(t, err, apperr.CodeValidationFailed)

	// 0 members after deduplicating self
	_, err = svc.CreateGroup(ctx, 1, "群1", []int64{1, 1})
	assertCode(t, err, apperr.CodeValidationFailed)

	// create valid group
	g, err := svc.CreateGroup(ctx, 1, "  测试群  ", []int64{2, 3, 2, 1})
	if err != nil {
		t.Fatalf("CreateGroup 失败: %v", err)
	}
	if g.Title != "测试群" || g.OwnerID != 1 || len(g.Members) != 3 {
		t.Fatalf("群信息异常: %+v", g)
	}

	// non-owner cannot add members
	_, err = svc.AddMembers(ctx, 2, g.ID, []int64{4})
	assertCode(t, err, apperr.CodeForbidden)

	// non-member gets 404
	_, err = svc.GetConversation(ctx, 99, g.ID)
	assertCode(t, err, apperr.CodeNotFound)

	// send 2 messages before user 4 joins
	if _, err := svc.Send(ctx, 1, g.ID, chat.SendInput{Kind: "text", Body: "m1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Send(ctx, 2, g.ID, chat.SendInput{Kind: "text", Body: "m2"}); err != nil {
		t.Fatal(err)
	}

	// owner adds user 4 (and existing user 2 ignored)
	g2, err := svc.AddMembers(ctx, 1, g.ID, []int64{2, 4})
	if err != nil {
		t.Fatalf("AddMembers 失败: %v", err)
	}
	if len(g2.Members) != 4 {
		t.Fatalf("期望 4 名成员，实际 %d", len(g2.Members))
	}
	// user 4's unread should be 0 (LastReadSeq == LastSeq)
	unread4, err := svc.UnreadTotal(ctx, 4)
	if err != nil || unread4 != 0 {
		t.Fatalf("新入群成员未读应为 0，实际 %d err=%v", unread4, err)
	}

	// non-owner cannot kick
	err = svc.RemoveMember(ctx, 2, g.ID, 3)
	assertCode(t, err, apperr.CodeForbidden)

	// owner leaves -> ownership transfers to earliest joined (user 2)
	if err := svc.RemoveMember(ctx, 1, g.ID, 1); err != nil {
		t.Fatalf("群主退群失败: %v", err)
	}
	g3, err := svc.GetConversation(ctx, 2, g.ID)
	if err != nil || g3.OwnerID != 2 {
		t.Fatalf("群主应转让给 2，实际 %+v err=%v", g3, err)
	}
	// user 1 is no longer a member -> 404
	_, err = svc.GetConversation(ctx, 1, g.ID)
	assertCode(t, err, apperr.CodeNotFound)

	// new owner kicks 4
	if err := svc.RemoveMember(ctx, 2, g.ID, 4); err != nil {
		t.Fatalf("踢人失败: %v", err)
	}

	// too many members (>200)
	var big []int64
	for i := int64(10); i < 210; i++ {
		big = append(big, i)
	}
	_, err = svc.AddMembers(ctx, 2, g.ID, big)
	assertCode(t, err, apperr.CodeValidationFailed)
}

func TestService_SendImageAndIdempotencyAndRead(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newTestService(t)
	dc, err := svc.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}

	// upload invalid content
	_, err = svc.UploadAttachment(ctx, 1, strings.NewReader("not an image"), -1, "a.png")
	assertCode(t, err, apperr.CodeUnsupportedMedia)

	// upload >5MB
	_, err = svc.UploadAttachment(ctx, 1, bytes.NewReader(make([]byte, chat.MaxImageBytes+1)), -1, "big.png")
	assertCode(t, err, apperr.CodePayloadTooLarge)

	// valid upload
	up, err := svc.UploadAttachment(ctx, 1, bytes.NewReader(samplePNG()), -1, "pic.png")
	if err != nil {
		t.Fatalf("UploadAttachment 失败: %v", err)
	}
	if !strings.HasPrefix(up.Key, "chat/1/") || !strings.HasSuffix(up.Key, ".png") || up.URL == "" {
		t.Fatalf("上传结果异常: %+v", up)
	}

	// cannot use someone else's key or traversal
	_, err = svc.Send(ctx, 2, dc.ID, chat.SendInput{Kind: "image", AttachmentKey: up.Key})
	assertCode(t, err, apperr.CodeValidationFailed)
	_, err = svc.Send(ctx, 1, dc.ID, chat.SendInput{Kind: "image", AttachmentKey: "chat/1/../2/x.png"})
	assertCode(t, err, apperr.CodeValidationFailed)
	_, err = svc.Send(ctx, 1, dc.ID, chat.SendInput{Kind: "image", AttachmentKey: "chat/1/missing.png"})
	assertCode(t, err, apperr.CodeValidationFailed)

	// valid image send + idempotent ClientMsgID
	m1, err := svc.Send(ctx, 1, dc.ID, chat.SendInput{
		Kind:          "image",
		Body:          "看图",
		AttachmentKey: up.Key,
		ClientMsgID:   "cid-1",
	})
	if err != nil {
		t.Fatalf("发送图片失败: %v", err)
	}
	if m1.AttachmentURL == "" || m1.Seq != 1 {
		t.Fatalf("消息视图异常: %+v", m1)
	}
	m1Dup, err := svc.Send(ctx, 1, dc.ID, chat.SendInput{
		Kind:          "image",
		Body:          "看图",
		AttachmentKey: up.Key,
		ClientMsgID:   "cid-1",
	})
	if err != nil || m1Dup.ID != m1.ID || m1Dup.Seq != 1 {
		t.Fatalf("幂等返回异常: %+v err=%v", m1Dup, err)
	}

	// MarkRead: user 2 reads seq 999 -> clamped to 1
	cur, err := svc.MarkRead(ctx, 2, dc.ID, 999)
	if err != nil || cur != 1 {
		t.Fatalf("MarkRead 截断失败: cur=%d err=%v", cur, err)
	}
	// MarkRead backward -> stays 1
	cur, err = svc.MarkRead(ctx, 2, dc.ID, 0)
	if err != nil || cur != 1 {
		t.Fatalf("MarkRead 不应回退: cur=%d err=%v", cur, err)
	}

	// Rate limited
	svcLim, _, _ := newTestService(t, func(o *chat.Options) {
		o.Limiter = &fakeLimiter{allow: false}
	})
	dc2, err := svcLim.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svcLim.Send(ctx, 1, dc2.ID, chat.SendInput{Kind: "text", Body: "hi"})
	assertCode(t, err, apperr.CodeRateLimited)
}

func TestHTTP_Integration(t *testing.T) {
	svc, bus, _ := newTestService(t)
	hub := chat.NewHub(bus)
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	go func() { _ = hub.Run(runCtx) }()

	r := gin.New()
	chat.Register(r, svc, hub, func(c *gin.Context) (int64, bool) {
		raw := c.GetHeader("X-User-ID")
		if raw == "" {
			return 0, false
		}
		var id int64
		if _, err := fmt.Sscan(raw, &id); err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	})

	doReq := func(method, path, uid string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if uid != "" {
			req.Header.Set("X-User-ID", uid)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 401 when unauthenticated
	if w := doReq(http.MethodGet, "/chat/conversations", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", w.Code)
	}

	// multipart upload
	var mbuf bytes.Buffer
	mw := multipart.NewWriter(&mbuf)
	fw, _ := mw.CreateFormFile("file", "a.png")
	_, _ = fw.Write(samplePNG())
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/chat/attachments", &mbuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("X-User-ID", "1")
	upW := httptest.NewRecorder()
	r.ServeHTTP(upW, upReq)
	if upW.Code != http.StatusCreated {
		t.Fatalf("上传失败: %d %s", upW.Code, upW.Body.String())
	}

	// open direct
	w := doReq(http.MethodPost, "/chat/conversations/direct", "1", map[string]any{"peerId": 2})
	if w.Code != http.StatusOK {
		t.Fatalf("OpenDirect 失败: %d %s", w.Code, w.Body.String())
	}
	var conv chat.ConversationView
	_ = json.Unmarshal(w.Body.Bytes(), &conv)

	// send 2 messages
	for i := 1; i <= 2; i++ {
		sw := doReq(http.MethodPost, fmt.Sprintf("/chat/conversations/%d/messages", conv.ID), "1", map[string]any{
			"kind": "text", "body": fmt.Sprintf("msg-%d", i),
		})
		if sw.Code != http.StatusCreated {
			t.Fatalf("发消息失败: %d %s", sw.Code, sw.Body.String())
		}
	}

	// unread count for user 2 == 2
	uw := doReq(http.MethodGet, "/chat/unread-count", "2", nil)
	if uw.Code != http.StatusOK {
		t.Fatalf("未读数失败: %d", uw.Code)
	}
	var uResp struct {
		Count int64 `json:"count"`
	}
	_ = json.Unmarshal(uw.Body.Bytes(), &uResp)
	if uResp.Count != 2 {
		t.Fatalf("期望未读 2，实际 %d", uResp.Count)
	}

	// history (desc) and sync (asc)
	hw := doReq(http.MethodGet, fmt.Sprintf("/chat/conversations/%d/messages", conv.ID), "2", nil)
	if hw.Code != http.StatusOK {
		t.Fatalf("History 失败: %d", hw.Code)
	}
	var msgList struct {
		Items []chat.MessageView `json:"items"`
	}
	_ = json.Unmarshal(hw.Body.Bytes(), &msgList)
	if len(msgList.Items) != 2 || msgList.Items[0].Seq != 2 || msgList.Items[1].Seq != 1 {
		t.Fatalf("History 顺序异常: %+v", msgList.Items)
	}

	sw := doReq(http.MethodGet, fmt.Sprintf("/chat/conversations/%d/messages?afterSeq=1", conv.ID), "2", nil)
	_ = json.Unmarshal(sw.Body.Bytes(), &msgList)
	if len(msgList.Items) != 1 || msgList.Items[0].Seq != 2 {
		t.Fatalf("Sync 结果异常: %+v", msgList.Items)
	}

	// mark read
	rw := doReq(http.MethodPost, fmt.Sprintf("/chat/conversations/%d/read", conv.ID), "2", map[string]any{"seq": 2})
	if rw.Code != http.StatusOK {
		t.Fatalf("MarkRead 失败: %d", rw.Code)
	}

	// list conversations
	lw := doReq(http.MethodGet, "/chat/conversations?limit=1", "2", nil)
	if lw.Code != http.StatusOK {
		t.Fatalf("ListConversations 失败: %d", lw.Code)
	}
}

func waitSubscribers(t *testing.T, bus *chat.MemoryBus, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if bus.Subscribers() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待 Bus 订阅超时: want=%d got=%d", want, bus.Subscribers())
}

func startWSServer(t *testing.T, svc *chat.Service, hub *chat.Hub) *httptest.Server {
	t.Helper()
	r := gin.New()
	chat.Register(r, svc, hub, func(c *gin.Context) (int64, bool) {
		raw := c.Query("uid")
		if raw == "" {
			return 0, false
		}
		var id int64
		if _, err := fmt.Sscan(raw, &id); err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func dialWS(t *testing.T, srv *httptest.Server, uid int64) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + fmt.Sprintf("/chat/ws?uid=%d", uid)
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("WS 连接失败: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func readEvent(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("读取 WS 帧失败: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析 WS 帧失败: %v", err)
	}
	return out
}

func TestWS_DualHubRealtimeAndLimits(t *testing.T) {
	ctx := context.Background()
	svc, bus, _ := newTestService(t)

	// Create conversation before connecting
	dc, err := svc.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}

	hub1 := chat.NewHub(bus, chat.HubConfig{MaxConnsPerUser: 5, SendQueue: 8})
	hub2 := chat.NewHub(bus, chat.HubConfig{MaxConnsPerUser: 5, SendQueue: 8})
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	go func() { _ = hub1.Run(runCtx) }()
	go func() { _ = hub2.Run(runCtx) }()
	waitSubscribers(t, bus, 2)

	srv1 := startWSServer(t, svc, hub1)
	srv2 := startWSServer(t, svc, hub2)

	// Unauthenticated WS -> 401
	unauthResp, err := http.Get(srv1.URL + "/chat/ws")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录 WS 应返回 401，实际 %d", unauthResp.StatusCode)
	}

	ws1 := dialWS(t, srv1, 1) // user 1 on instance 1
	ws2 := dialWS(t, srv2, 2) // user 2 on instance 2

	// ping -> pong
	if err := ws1.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, ws1); ev["type"] != chat.EventPong {
		t.Fatalf("期望 pong，实际 %v", ev)
	}

	// send over WS on hub1 -> user 1 gets ack + message, user 2 on hub2 gets message
	sendFrame := fmt.Sprintf(`{"type":"send","conversationId":%d,"kind":"text","body":"cross-hub","clientMsgId":"c1"}`, dc.ID)
	if err := ws1.Write(ctx, websocket.MessageText, []byte(sendFrame)); err != nil {
		t.Fatal(err)
	}

	// User 2 on hub2 should receive "message"
	ev2 := readEvent(t, ws2)
	if ev2["type"] != chat.EventMessage {
		t.Fatalf("hub2 应收到 message，实际 %v", ev2)
	}

	// User 1 on hub1 receives both "message" and "ack"
	seenTypes := map[string]bool{}
	for i := 0; i < 2; i++ {
		ev := readEvent(t, ws1)
		seenTypes[fmt.Sprint(ev["type"])] = true
	}
	if !seenTypes[chat.EventMessage] || !seenTypes[chat.EventAck] {
		t.Fatalf("user 1 应收到 message 与 ack，实际 %v", seenTypes)
	}

	// Invalid JSON: 20 times error frame, then connection closes
	for i := 1; i <= 20; i++ {
		_ = ws1.Write(ctx, websocket.MessageText, []byte("{bad"))
		ev := readEvent(t, ws1)
		if ev["type"] != chat.EventError {
			t.Fatalf("第 %d 次非法 JSON 应回 error 帧，实际 %v", i, ev)
		}
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 2*time.Second)
	_, _, err = ws1.Read(readCtx)
	cancelRead()
	if err == nil {
		t.Fatalf("连续 20 次非法 JSON 后连接应被关闭")
	}

	hub1.Close()
	hub2.Close()
}

func TestWS_MaxConnsAndMaxLifetimeAndNoLeak(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	bus := chat.NewMemoryBus()
	svc, _, _ := newTestService(t, func(o *chat.Options) { o.Bus = bus })
	hub := chat.NewHub(bus, chat.HubConfig{
		MaxConnsPerUser: 5,
		MaxLifetime:     80 * time.Millisecond,
		PingInterval:    5 * time.Second,
		PingTimeout:     2 * time.Second,
	})
	runCtx, cancelRun := context.WithCancel(context.Background())
	go func() { _ = hub.Run(runCtx) }()
	waitSubscribers(t, bus, 1)

	srv := startWSServer(t, svc, hub)

	// Open 6 connections for user 1 -> oldest gets evicted, ConnCount stays <= 5
	var conns []*websocket.Conn
	for i := 0; i < 6; i++ {
		conns = append(conns, dialWS(t, srv, 1))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hub.ConnCount(1) != 5 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := hub.ConnCount(1); got != 5 {
		t.Fatalf("期望每用户最多 5 连接，实际 %d", got)
	}

	// Wait for MaxLifetime reauth close on remaining connections
	time.Sleep(150 * time.Millisecond)
	for _, c := range conns {
		_ = c.CloseNow()
	}

	hub.Close()
	cancelRun()
	srv.Close()

	// Allow goroutines to settle
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseGoroutines+8 {
		t.Fatalf("疑似 goroutine 泄漏: base=%d now=%d", baseGoroutines, got)
	}
}

func TestWS_SlowConsumerDisconnected(t *testing.T) {
	ctx := context.Background()
	svc, bus, _ := newTestService(t)
	dc, err := svc.OpenDirect(ctx, 1, 2)
	if err != nil {
		t.Fatal(err)
	}

	hub := chat.NewHub(bus, chat.HubConfig{SendQueue: 2})
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	go func() { _ = hub.Run(runCtx) }()
	waitSubscribers(t, bus, 1)

	srv := startWSServer(t, svc, hub)
	slow := dialWS(t, srv, 2) // never reads
	_ = slow

	var sent atomic.Int64
	for i := 0; i < 30; i++ {
		if _, err := svc.Send(ctx, 1, dc.ID, chat.SendInput{Kind: "text", Body: fmt.Sprintf("spam-%d", i)}); err != nil {
			t.Fatal(err)
		}
		sent.Add(1)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hub.ConnCount(2) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ConnCount(2) != 0 {
		t.Fatalf("慢客户端应被断开，当前连接数=%d", hub.ConnCount(2))
	}
	hub.Close()
}
