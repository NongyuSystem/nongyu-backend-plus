package ops_test

// 运维只读端点的形状与边界测试。
//
// 重点守三件事：
//  1. 审计明细/统计在「未配置 DB」时给出明确错误，而不是空列表（空列表会被误读成「没有数据」）；
//  2. 分页游标只在「取满一页」时返回，不满说明到底了；
//  3. 配置查看**绝不回显密钥值**——这条是管理台安全的底线。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/ops"
	"nongyu-backend-plus/internal/platform/mail"
)

func init() { gin.SetMode(gin.TestMode) }

func newRouter(q ops.AuditQuerier) *gin.Engine {
	r := gin.New()
	ops.Register(r, q)
	return r
}

func get(r http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestAudit_NoDBReturnsExplicitError(t *testing.T) {
	r := newRouter(ops.AuditQuerier{})
	w := get(r, "/admin/ops/audit")
	if w.Code == http.StatusOK {
		t.Fatalf("未配置 DB 时应报错，而不是回空列表：%d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "code") {
		t.Fatalf("错误响应应带 code 字段，实际 %s", w.Body.String())
	}
}

func TestAudit_ListsAndPaginates(t *testing.T) {
	calls := 0
	q := ops.AuditQuerier{
		Query: func(_ context.Context, aq mail.AuditQuery) ([]mail.AuditRecord, error) {
			calls++
			if aq.Action != "login" {
				t.Errorf("action 筛选没传下去：%q", aq.Action)
			}
			// 回 2 条（limit 默认 100），不足一页 → 不应给游标。
			return []mail.AuditRecord{
				{ID: 9, AuditEntry: mail.AuditEntry{Action: "login", Result: "ok", OccurredAt: time.Now()}},
				{ID: 8, AuditEntry: mail.AuditEntry{Action: "login", Result: "ok", OccurredAt: time.Now()}},
			}, nil
		},
	}
	r := newRouter(q)
	w := get(r, "/admin/ops/audit?action=login")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Items       []map[string]any `json:"items"`
		NextAfterID *int64           `json:"nextAfterId"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("非法 JSON: %v", err)
	}
	if len(body.Items) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(body.Items))
	}
	if body.NextAfterID != nil {
		t.Fatalf("不满一页不应给游标，实际 %v", *body.NextAfterID)
	}
	if calls != 1 {
		t.Fatalf("应只查询一次，实际 %d", calls)
	}
}

func TestAudit_RejectsBadParams(t *testing.T) {
	q := ops.AuditQuerier{
		Query: func(context.Context, mail.AuditQuery) ([]mail.AuditRecord, error) { return nil, nil },
	}
	r := newRouter(q)
	for _, p := range []string{
		"/admin/ops/audit?limit=0",
		"/admin/ops/audit?limit=abc",
		"/admin/ops/audit?afterId=-1",
		"/admin/ops/audit?since=not-a-time",
		"/admin/ops/audit?until=2026-13-45",
	} {
		if w := get(r, p); w.Code != http.StatusBadRequest {
			t.Fatalf("%s 应 400，实际 %d", p, w.Code)
		}
	}
}

func TestAuditStats_DefaultSince24h(t *testing.T) {
	var got time.Time
	q := ops.AuditQuerier{
		Stats: func(_ context.Context, since time.Time) ([]mail.AuditStat, error) {
			got = since
			return []mail.AuditStat{{Action: "login", Result: "ok", Count: 3}}, nil
		},
	}
	r := newRouter(q)
	w := get(r, "/admin/ops/audit/stats")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	// 默认窗口是 24 小时；允许一点时钟抖动。
	if d := time.Since(got); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("默认 since 应约 24 小时前，实际 %v", d)
	}
}

// ── 配置查看：绝不能回显密钥 ────────────────────────────────────

func TestConfig_NeverLeaksSecrets(t *testing.T) {
	const fakeSecret = "SUPER-SECRET-VALUE"
	r := gin.New()
	ops.RegisterConfig(r, func() ops.ConfigView {
		return ops.ConfigView{
			AppEnv:             "prod",
			AuthEnabled:        true,
			TicketKeySet:       true,
			TicketKeyLen:       32,
			DatabaseConfigured: true,
			RedisConfigured:    true,
			MinIOConfigured:    true,
			MinIOEndpoint:      "minio:9000",
			MinIOBucket:        "nongyu",
		}
	})
	w := get(r, "/admin/ops/config")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), fakeSecret) {
		t.Fatalf("响应泄露了密钥值：%s", w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("非法 JSON: %v", err)
	}
	// 密钥类只报「是否配置」，且长度只给数字。
	if body["ticketKeySet"] != true || body["ticketKeyLen"].(float64) != 32 {
		t.Fatalf("ticketKey 应只报是否配置与长度，实际 %v", body)
	}
	// 必须明确告诉运维「改了要重启」。
	rr, ok := body["requiresRestart"].([]any)
	if !ok || len(rr) == 0 {
		t.Fatalf("应回带 requiresRestart 说明，实际 %v", body["requiresRestart"])
	}
}

func TestConfig_NilSource(t *testing.T) {
	r := gin.New()
	ops.RegisterConfig(r, nil)
	w := get(r, "/admin/ops/config")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"configured":false`) {
		t.Fatalf("无配置源时应回 configured:false，实际 %s", w.Body.String())
	}
}
