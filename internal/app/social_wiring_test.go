package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nongyu-backend-plus/internal/app/notify"
	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/content/chat"
	chatstore "nongyu-backend-plus/internal/content/chat/store"
	"nongyu-backend-plus/internal/content/friend"
	friendstore "nongyu-backend-plus/internal/content/friend/store"
	"nongyu-backend-plus/internal/message"
	messagestore "nongyu-backend-plus/internal/message/store"
)

// TestSocialWiring_FriendGateChatAndNotify 验证跨域编排：
// 1. 非好友不能建单聊（CanChat = friendSvc.CanInteract）；
// 2. 加好友申请/同意会派生站内通知（SourceDomain="friend"）；
// 3. 同意后可建单聊并发送消息；
// 4. 拉黑后单聊发送立即被拒，但历史消息仍可读。
func TestSocialWiring_FriendGateChatAndNotify(t *testing.T) {
	ctx := context.Background()
	clock := nopClock{now: time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)}

	msgRepo := messagestore.NewMessageMemoryRepo(clock.Now)
	msgSvc := message.New(message.Options{
		Repo:       msgRepo,
		Clock:      clock,
		UserExists: func(context.Context, int64) (bool, error) { return true, nil },
	})
	notifier := notify.New(notify.Options{
		Sink:     notifySink{svc: msgSvc},
		Capacity: 64,
	})
	defer notifier.Flush()

	friendSvc := friend.New(friend.Options{
		Repo:       friendstore.NewFriendMemoryRepo(clock.Now),
		Clock:      clock,
		UserExists: func(context.Context, int64) (bool, error) { return true, nil },
	})
	friendSvc.SetHook(friendNotifyAdapter{notify: notifier}.Handle)

	bus := chat.NewMemoryBus()
	chatSvc := chat.New(chat.Options{
		Repo:    chatstore.NewChatMemoryRepo(clock.Now),
		Clock:   clock,
		CanChat: friendSvc.CanInteract,
		Bus:     bus,
	})

	// 1. 非好友开单聊 → 被拒
	if _, err := chatSvc.OpenDirect(ctx, 101, 202); err == nil {
		t.Fatal("非好友不应允许建立单聊")
	}

	// 2. 101 向 202 发好友申请 → 202 同意
	res, err := friendSvc.SendRequest(ctx, 101, 202, "你好")
	if err != nil || res.AutoAccepted {
		t.Fatalf("SendRequest 失败：err=%v res=%+v", err, res)
	}
	if _, err := friendSvc.AcceptRequest(ctx, 202, res.Request.ID); err != nil {
		t.Fatalf("AcceptRequest 失败：%v", err)
	}
	notifier.Flush()

	// 3. 站内通知应各收到 1 条
	list202, err := msgSvc.List(ctx, message.ListFilter{RecipientID: 202}, message.PageCursor{}, 10)
	if err != nil || len(list202.Items) != 1 || list202.Items[0].SourceDomain != "friend" {
		t.Fatalf("202 应收到好友申请通知，实际 %+v, err=%v", list202, err)
	}
	list101, err := msgSvc.List(ctx, message.ListFilter{RecipientID: 101}, message.PageCursor{}, 10)
	if err != nil || len(list101.Items) != 1 || list101.Items[0].SourceDomain != "friend" {
		t.Fatalf("101 应收到申请通过通知，实际 %+v, err=%v", list101, err)
	}

	// 4. 成为好友后可建单聊并发消息
	conv, err := chatSvc.OpenDirect(ctx, 101, 202)
	if err != nil {
		t.Fatalf("好友建单聊失败：%v", err)
	}
	if _, err := chatSvc.Send(ctx, 101, conv.ID, chat.SendInput{Kind: string(chat.KindText), Body: "hi"}); err != nil {
		t.Fatalf("好友发消息失败：%v", err)
	}

	// 5. 202 拉黑 101 → 101 立即无法发消息，但历史可读
	if err := friendSvc.Block(ctx, 202, 101); err != nil {
		t.Fatalf("Block 失败：%v", err)
	}
	if _, err := chatSvc.Send(ctx, 101, conv.ID, chat.SendInput{Kind: string(chat.KindText), Body: "blocked?"}); err == nil {
		t.Fatal("拉黑后不应允许继续发送")
	}
	hist, err := chatSvc.History(ctx, 101, conv.ID, 0, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("拉黑后历史仍应可读，实际 %+v, err=%v", hist, err)
	}
}

// TestSocialWiring_AppMountAndAuth 验证 app.New 挂载后未登录访问返回 401 且可正常 Shutdown。
func TestSocialWiring_AppMountAndAuth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := New(config.Config{
		Addr:    "127.0.0.1:0",
		AuthKey: "test-auth-key-for-social-wiring",
	}, logger)
	if err != nil {
		t.Fatalf("app.New 失败：%v", err)
	}
	defer func() {
		_ = a.Shutdown(2 * time.Second)
	}()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/friends"},
		{http.MethodGet, "/chat/conversations"},
		{http.MethodGet, "/chat/ws"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录期望 401，实际 %d", tc.method, tc.path, rec.Code)
		}
	}
}
