package feed

// handler 层的契约测试：用 gin + httptest 直接打真实路由。
//
// 为什么不用真服务 + 真签名：NY1 签名是客户端侧的能力，验它属于集成测试；
// 而这里要验的是**参数解析、错误码映射、响应形状**——这些用 httptest 一次搞定，
// 不依赖密钥与端口。（真服务冒烟另见 smokecmd。）
//
// 鉴权中间件这里用一行「注入身份」代替：本域 handler 不读身份（内容流是只读的），
// 所以其实连注入都不需要；保留它是为了与真装配一致，避免将来加了
// 按用户过滤的逻辑却测试不到。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// 两个小别名，避免测试里到处写长表达式。
func contextTODO() context.Context { return context.Background() }
func itoa(v int64) string          { return strconv.FormatInt(v, 10) }

func newTestRouter(svc *Service) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, svc)
	return r
}

func newHTTPService() *Service {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	return New(repo).WithClock(func() time.Time { return base })
}

func getJSON(t *testing.T, r *gin.Engine, target string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

// TestHTTPEmptyFeed 验证空流返回 200 + 空数组（不是 404 / null）。
func TestHTTPEmptyFeed(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, body := getJSON(t, r, "/feed")
	if code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", code, body)
	}
	var resp listResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("响应非法：%v（%s）", err, body)
	}
	// 空列表必须是 []，不能是 null —— null 会让客户端多写一层判空。
	if resp.Items == nil {
		t.Fatal("items 应为空数组而不是 null")
	}
	if len(resp.Items) != 0 {
		t.Fatalf("应为空，实际 %d 条", len(resp.Items))
	}
	if resp.HasMore {
		t.Fatal("空流 hasMore 应为 false")
	}
}

// TestHTTPInvalidSource 验证未知来源回 400 + invalid_source。
func TestHTTPInvalidSource(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, body := getJSON(t, r, "/feed?source=bogus")
	if code != http.StatusBadRequest {
		t.Fatalf("应 400，实际 %d（%s）", code, body)
	}
	var er errorResponse
	if err := json.Unmarshal(body, &er); err != nil {
		t.Fatalf("响应非法：%v", err)
	}
	if er.Code != codeInvalidSource {
		t.Fatalf("错误码应为 %q，实际 %q", codeInvalidSource, er.Code)
	}
}

// TestHTTPInvalidCursor 验证非法游标回 400 + invalid_cursor。
func TestHTTPInvalidCursor(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, body := getJSON(t, r, "/feed?cursor=%E5%9D%8F")
	if code != http.StatusBadRequest {
		t.Fatalf("应 400，实际 %d（%s）", code, body)
	}
	var er errorResponse
	json.Unmarshal(body, &er)
	if er.Code != codeInvalidCursor {
		t.Fatalf("错误码应为 %q，实际 %q", codeInvalidCursor, er.Code)
	}
}

// TestHTTPInvalidPinned 验证非法 pinned 回 400。
func TestHTTPInvalidPinned(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, _ := getJSON(t, r, "/feed?pinned=xx")
	if code != http.StatusBadRequest {
		t.Fatalf("应 400，实际 %d", code)
	}
}

// TestHTTPInvalidTimeRange 验证时间格式错与 from>to 都回 400。
func TestHTTPInvalidTimeRange(t *testing.T) {
	r := newTestRouter(newHTTPService())

	if code, _ := getJSON(t, r, "/feed?from=bad"); code != http.StatusBadRequest {
		t.Fatalf("from 格式错应 400，实际 %d", code)
	}
	if code, _ := getJSON(t, r, "/feed?from=2026-12-31T00:00:00Z&to=2026-01-01T00:00:00Z"); code != http.StatusBadRequest {
		t.Fatalf("from>to 应 400，实际 %d", code)
	}
}

// TestHTTPDetailNotFound 验证不存在的详情回 404。
func TestHTTPDetailNotFound(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, body := getJSON(t, r, "/feed/999")
	if code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d（%s）", code, body)
	}
}

// TestHTTPDetailBadID 验证非法 id 回 400。
func TestHTTPDetailBadID(t *testing.T) {
	r := newTestRouter(newHTTPService())
	code, _ := getJSON(t, r, "/feed/abc")
	if code != http.StatusBadRequest {
		t.Fatalf("应 400，实际 %d", code)
	}
}

// TestHTTPListReturnsPagedShape 验证响应形状完整。
func TestHTTPListReturnsPagedShape(t *testing.T) {
	svc := newHTTPService()
	ctx := contextTODO()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 造 3 条
	for i := 0; i < 3; i++ {
		it, err := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1),
			Title:       "内容" + string(rune('A'+i)),
			PublishedAt: base.Add(-time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatalf("构造失败：%v", err)
		}
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	r := newTestRouter(svc)
	code, body := getJSON(t, r, "/feed?limit=2")
	if code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", code)
	}

	var resp listResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("响应非法：%v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("limit=2 应返回 2 条，实际 %d", len(resp.Items))
	}
	if !resp.HasMore {
		t.Fatal("还有下一页，hasMore 应为 true")
	}
	if resp.Next == "" {
		t.Fatal("有下一页时 next 不应为空")
	}

	// 用 next 取第二页
	code2, body2 := getJSON(t, r, "/feed?limit=2&cursor="+url.QueryEscape(resp.Next))
	if code2 != http.StatusOK {
		t.Fatalf("第二页应 200，实际 %d（%s）", code2, body2)
	}
	var resp2 listResponse
	json.Unmarshal(body2, &resp2)
	if len(resp2.Items) != 1 {
		t.Fatalf("第二页应剩 1 条，实际 %d", len(resp2.Items))
	}
	if resp2.HasMore {
		t.Fatal("最后一页 hasMore 应为 false")
	}

	// 两页内容不能重复
	if resp.Items[0].ID == resp2.Items[0].ID {
		t.Fatal("两页出现了相同内容")
	}
}

// TestHTTPDetailReturnsPayload 验证 payload 以 JSON 对象透出而非 base64。
func TestHTTPDetailReturnsPayload(t *testing.T) {
	svc := newHTTPService()
	ctx := contextTODO()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	it, err := BuildItem(SourceInput{
		SourceType: SourcePost, SourceID: 1, Title: "带 payload",
		PublishedAt: base,
		Extra:       map[string]any{"authorName": "张三"},
	})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	r := newTestRouter(svc)
	code, body := getJSON(t, r, "/feed/"+itoa(it.ID))
	if code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", code, body)
	}

	var v itemView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("响应非法：%v（%s）", err, body)
	}
	// payload 必须是对象，不能是 base64 字符串
	m, ok := v.Payload.(map[string]any)
	if !ok {
		t.Fatalf("payload 应为 JSON 对象，实际 %T（%v）", v.Payload, v.Payload)
	}
	if m["authorName"] != "张三" {
		t.Fatalf("payload 内容不对：%v", m)
	}
}
