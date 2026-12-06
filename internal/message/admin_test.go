package message_test

// 消息域管理端的守护测试。
//
// 重点守四条：
//  1. AdminList **不受收件人过滤**——这是管理端与用户端的核心区别，
//     绝不能因为复用用户端的 ListFilter 而把所有人消息都漏掉；
//  2. 管理员发通知走**通知通道**（kind=notification），幂等合并，重复发不刷屏；
//  3. 管理员给自己发通知是合法的（Emit 的 IsSelfEmit 只针对业务派生，不适用于显式通知）；
//  4. 参数校验：空标题/空收件人被拒。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/message"
	"nongyu-backend-plus/internal/message/store"
)

func init() { gin.SetMode(gin.TestMode) }

func newSvc() (*message.Service, *store.MessageMemoryRepo) {
	repo := store.NewMessageMemoryRepo(messageClock{}.Now)
	svc := message.New(message.Options{
		Repo:       repo,
		Clock:      messageClock{},
		UserExists: func(context.Context, int64) (bool, error) { return true, nil },
	})
	return svc, repo
}

type messageClock struct{}

func (messageClock) Now() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) }

func TestAdminList_NoRecipientFilter(t *testing.T) {
	svc, repo := newSvc()
	ctx := context.Background()
	// 造两条不同收件人的消息。
	repo.Create(ctx, &message.Message{RecipientID: 1, Kind: kindOf("internal"), SenderID: 9, Title: "A", Body: "a"})
	repo.Create(ctx, &message.Message{RecipientID: 2, Kind: kindOf("internal"), SenderID: 9, Title: "B", Body: "b"})

	rows, err := svc.AdminList(ctx, 0, "", message.PageCursor{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("不限收件人时应返回全部 2 条，实际 %d", len(rows))
	}
	// 限定收件人时应只剩 1 条。
	rows, err = svc.AdminList(ctx, 2, "", message.PageCursor{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Title != "B" {
		t.Fatalf("按收件人筛选结果不对：%+v", rows)
	}
}

func kindOf(s string) message.Kind { return message.Kind(s) }

func TestAdminNotify_CreatesNotifications(t *testing.T) {
	svc, _ := newSvc()
	ctx := context.Background()

	failed, err := svc.AdminNotify(ctx, message.AdminNotifyInput{
		Title: "系统维护", Body: "今晚 22:00 维护",
		RecipientIDs: []int64{1, 2, 3},
		SourceDomain: "admin", SourceObjectID: "maint-001",
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("发送应成功，failed=%v err=%v", failed, err)
	}
	// 再发一次同样幂等键：应合并，每人仍只有 1 条。
	svc.AdminNotify(ctx, message.AdminNotifyInput{
		Title: "系统维护", Body: "今晚 22:00 维护",
		RecipientIDs: []int64{1, 2, 3},
		SourceDomain: "admin", SourceObjectID: "maint-001",
	})
	rows, err := svc.AdminList(ctx, 0, kindOf("notification"), message.PageCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("同幂等键重复发应合并为 3 条，实际 %d", len(rows))
	}
}

func TestAdminNotify_AllowsSelfNotify(t *testing.T) {
	svc, _ := newSvc()
	// 管理员给自己发通知是合法的显式操作，不能被 IsSelfEmit 静默丢掉。
	failed, err := svc.AdminNotify(context.Background(), message.AdminNotifyInput{
		Title: "提醒自己", Body: "别忘了", RecipientIDs: []int64{7},
		SourceDomain: "admin", SourceObjectID: "self-1",
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("管理员给自己发通知应成功，failed=%v err=%v", failed, err)
	}
}

func TestAdminNotify_RejectsEmptyInput(t *testing.T) {
	svc, _ := newSvc()
	if _, err := svc.AdminNotify(context.Background(), message.AdminNotifyInput{
		Title: "x", RecipientIDs: nil,
	}); err == nil {
		t.Fatal("空收件人应被拒绝")
	}
	if _, err := svc.AdminNotify(context.Background(), message.AdminNotifyInput{
		Title: "", RecipientIDs: []int64{1},
	}); err == nil {
		t.Fatal("空标题应被拒绝")
	}
}

// ── HTTP 层 ────────────────────────────────────────────────────

func TestAdminNotifyEndpoint_Validation(t *testing.T) {
	svc, _ := newSvc()
	r := gin.New()
	message.RegisterAdmin(r, svc)

	for _, body := range []string{
		`{"title":"x","recipientIds":[]}`,
		`{"title":"","recipientIds":[1]}`,
		`not-json`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/messages/notify", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body=%s 应 400，实际 %d", body, w.Code)
		}
	}
}

func TestAdminNotifyEndpoint_Success(t *testing.T) {
	svc, _ := newSvc()
	r := gin.New()
	message.RegisterAdmin(r, svc)

	w := httptest.NewRecorder()
	body := `{"title":"公告","body":"内容","recipientIds":[1,2],"sourceObjectId":"n1"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/messages/notify", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Sent int  `json:"sent"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.OK || resp.Sent != 2 {
		t.Fatalf("响应不对：%s err=%v", w.Body.String(), err)
	}
}
