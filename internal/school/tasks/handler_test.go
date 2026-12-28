package tasks

// 本文件是任务板的 HTTP 层契约测试：用 gin + httptest 直接打真实路由，
// 不依赖启动整个服务，也不依赖任何外部凭据（网关票/PG/Redis）。
//
// 为什么要有它：service_test.go 只证明了业务逻辑对，但「路由有没有挂上」
// 「userID 是不是从上下文取而不是从请求体」这类问题只有走 HTTP 层才暴露。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

// newTestRouter 构造一个只挂了任务板路由的最小引擎。
//
// 中间件这里用一行「把身份写进上下文」代替真实认证：
// 任务板 handler 只从 school.CtxUserID 取身份，注入这个键就足以测试它。
func newTestRouter(svc *Service, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if userID != "" {
			c.Set(school.CtxUserID, userID)
		}
		c.Next()
	})
	Register(r, svc)
	return r
}

func newHTTPService() *Service {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	return New(NewMemoryStore()).WithClock(func() time.Time { return now })
}

// doJSON 发一个请求并返回状态码与响应体。
func doJSON(t *testing.T, r *gin.Engine, method, path string, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("编码请求体失败：%v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

// TestHTTPBoardRequiresAuth 验证无身份时 401，而不是把 userID 当 0 处理。
func TestHTTPBoardRequiresAuth(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "") // 不注入身份

	code, body := doJSON(t, r, http.MethodGet, "/school/tasks/board", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("无身份应 401，实际 %d（body=%s）", code, body)
	}
	var er errorResponse
	if err := json.Unmarshal(body, &er); err != nil {
		t.Fatalf("错误响应不是合法 JSON：%v", err)
	}
	if er.Code != codeUnauthorized {
		t.Fatalf("错误码应为 %q，实际 %q", codeUnauthorized, er.Code)
	}
}

// TestHTTPBoardEmpty 验证空任务板返回 200 且 stale=true（从未同步过）。
func TestHTTPBoardEmpty(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	code, body := doJSON(t, r, http.MethodGet, "/school/tasks/board", nil)
	if code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", code, body)
	}
	var resp boardResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（body=%s）", err, body)
	}
	if len(resp.Items) != 0 {
		t.Fatalf("空板不该有 item，实际 %d", len(resp.Items))
	}
	if !resp.SyncState.Stale {
		t.Fatal("从未同步时 stale 应为 true")
	}
}

// TestHTTPSyncThenBoard 是主路径：回传 → 查询，验证数据贯通。
func TestHTTPSyncThenBoard(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	reqBody := map[string]any{
		"op":       "sync",
		"semester": "2026-2027-1",
		"courses": []map[string]any{
			{
				"classId":    "300529211",
				"courseName": "人工智能导论",
				"tasks": []map[string]any{
					{
						"taskId":    "1",
						"taskName":  "实验报告汇总",
						"taskType":  "上传文件",
						"deadline":  "2026-12-31T23:59:00+08:00",
						"status":    "unsubmitted",
						"canSubmit": true,
					},
				},
			},
		},
	}
	code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", reqBody)
	if code != http.StatusOK {
		t.Fatalf("sync 应 200，实际 %d（body=%s）", code, body)
	}
	var sr SyncResult
	if err := json.Unmarshal(body, &sr); err != nil {
		t.Fatalf("sync 响应非法：%v", err)
	}
	if sr.Added != 1 || !sr.ShouldNotify {
		t.Fatalf("应新增 1 条并提示，实际 %+v", sr)
	}

	// 再查板
	code, body = doJSON(t, r, http.MethodGet, "/school/tasks/board", nil)
	if code != http.StatusOK {
		t.Fatalf("board 应 200，实际 %d", code)
	}
	var br boardResponse
	if err := json.Unmarshal(body, &br); err != nil {
		t.Fatalf("board 响应非法：%v", err)
	}
	if len(br.Items) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(br.Items))
	}
	it := br.Items[0]
	if it.TaskKey != "300529211:1" {
		t.Fatalf("taskKey 应为 300529211:1，实际 %q", it.TaskKey)
	}
	if it.CourseName != "人工智能导论" || it.TaskName != "实验报告汇总" {
		t.Fatalf("字段没透出：%+v", it)
	}
	if !it.IsNew {
		t.Fatal("刚同步的条目应为 isNew")
	}
	if br.SyncState.Stale {
		t.Fatal("同步过后 stale 应为 false")
	}
	if br.Summary.Total != 1 || br.Summary.Unread != 1 || br.Summary.Unsubmitted != 1 {
		t.Fatalf("汇总不对：%+v", br.Summary)
	}
}

// TestHTTPSyncIdempotent 验证重复回传在 HTTP 层也是 unchanged。
func TestHTTPSyncIdempotent(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	reqBody := map[string]any{
		"op": "sync",
		"courses": []map[string]any{{
			"classId": "c1", "courseName": "课",
			"tasks": []map[string]any{{
				"taskId": "1", "taskName": "t", "status": "unsubmitted",
			}},
		}},
	}
	if code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", reqBody); code != http.StatusOK {
		t.Fatalf("首次 sync 应 200，实际 %d（%s）", code, body)
	}
	code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", reqBody)
	if code != http.StatusOK {
		t.Fatalf("二次 sync 应 200，实际 %d", code)
	}
	var sr SyncResult
	if err := json.Unmarshal(body, &sr); err != nil {
		t.Fatalf("响应非法：%v", err)
	}
	if sr.Added != 0 || sr.Updated != 0 || sr.Unchanged != 1 {
		t.Fatalf("重复回传应全 unchanged，实际 %+v", sr)
	}
	if sr.ShouldNotify {
		t.Fatal("无新任务不该提示")
	}
	if !strings.Contains(string(body), `"newTaskKeys":[]`) {
		t.Fatalf("无新任务时 newTaskKeys 应为 [] 而非 null：%s", body)
	}
}

// TestHTTPAckFlow 验证 op=ack 的已读/忽略/恢复。
func TestHTTPAckFlow(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	// 先同步一条
	syncBody := map[string]any{
		"op": "sync",
		"courses": []map[string]any{{
			"classId": "c1", "courseName": "课",
			"tasks": []map[string]any{{"taskId": "1", "taskName": "t", "status": "unsubmitted"}},
		}},
	}
	if code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", syncBody); code != http.StatusOK {
		t.Fatalf("sync 失败 %d（%s）", code, body)
	}

	// 标记已读
	ackBody := map[string]any{"op": "ack", "action": "read", "taskKeys": []string{"c1:1"}}
	code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", ackBody)
	if code != http.StatusOK {
		t.Fatalf("ack read 应 200，实际 %d（%s）", code, body)
	}
	var ar AckResult
	if err := json.Unmarshal(body, &ar); err != nil {
		t.Fatalf("ack 响应非法：%v", err)
	}
	if ar.Affected != 1 || ar.UnreadLeft != 0 {
		t.Fatalf("已读后应 affected=1 unreadLeft=0，实际 %+v", ar)
	}

	// 恢复
	restoreBody := map[string]any{"op": "ack", "action": "restore", "taskKeys": []string{"c1:1"}}
	code, body = doJSON(t, r, http.MethodPost, "/school/tasks/sync", restoreBody)
	if code != http.StatusOK {
		t.Fatalf("ack restore 应 200，实际 %d", code)
	}
	if err := json.Unmarshal(body, &ar); err != nil {
		t.Fatalf("响应非法：%v", err)
	}
	if ar.UnreadLeft != 1 {
		t.Fatalf("恢复后应未读 1，实际 %d", ar.UnreadLeft)
	}
}

// TestHTTPInvalidBody 验证非法 JSON 回 400 而不是 500。
func TestHTTPInvalidBody(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	req := httptest.NewRequest(http.MethodPost, "/school/tasks/sync", bytes.NewBufferString("{not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestHTTPInvalidTaskData 验证脏数据回 400 并带 invalid_task_data。
func TestHTTPInvalidTaskData(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	bad := map[string]any{
		"op": "sync",
		"courses": []map[string]any{{
			"classId": "c1", "courseName": "课",
			"tasks": []map[string]any{{
				"taskId": "1", "taskName": "t", "status": "weird", // 非法状态
			}},
		}},
	}
	code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", bad)
	if code != http.StatusBadRequest {
		t.Fatalf("脏数据应 400，实际 %d（%s）", code, body)
	}
	var er errorResponse
	if err := json.Unmarshal(body, &er); err != nil {
		t.Fatalf("响应非法：%v", err)
	}
	if er.Code != codeInvalidData {
		t.Fatalf("错误码应为 %q，实际 %q", codeInvalidData, er.Code)
	}
}

// TestHTTPUnknownOp 验证未知 op 被拒。
func TestHTTPUnknownOp(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "202500002")

	code, body := doJSON(t, r, http.MethodPost, "/school/tasks/sync", map[string]any{"op": "delete"})
	if code != http.StatusBadRequest {
		t.Fatalf("未知 op 应 400，实际 %d（%s）", code, body)
	}
}

// TestHTTPUserIDNotFromBody 是一条安全红线测试。
//
// 请求体里塞 userID 必须无效：身份只认认证上下文。
// 否则任何人都能读写别人的任务板。
func TestHTTPUserIDNotFromBody(t *testing.T) {
	svc := newHTTPService()
	r := newTestRouter(svc, "111") // 上下文身份是 111

	body := map[string]any{
		"op":     "sync",
		"userID": 999, // 试图冒充别人
		"courses": []map[string]any{{
			"classId": "c1", "courseName": "课",
			"tasks": []map[string]any{{"taskId": "1", "taskName": "t", "status": "unsubmitted"}},
		}},
	}
	if code, resp := doJSON(t, r, http.MethodPost, "/school/tasks/sync", body); code != http.StatusOK {
		t.Fatalf("sync 应 200，实际 %d（%s）", code, resp)
	}

	// 数据必须落在 111 名下
	if _, err := svc.store.Get(context.Background(), 111, "c1:1"); err != nil {
		t.Fatalf("数据应落在上下文身份 111 名下：%v", err)
	}
	// 999 名下必须没有数据
	if _, err := svc.store.Get(context.Background(), 999, "c1:1"); err == nil {
		t.Fatal("请求体里的 userID 不该生效——数据被写到了 999 名下")
	}
}
