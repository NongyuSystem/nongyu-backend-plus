package xsgz

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

// portalDoer 统一处理 PC 子应用测试所需的 EnterHall + 业务接口响应。
func newPortalDoer(t *testing.T, handler func(req *http.Request) (int, string)) *stubDoer {
	t.Helper()
	return &stubDoer{respond: func(req *http.Request, _ []byte) (int, string) {
		switch req.URL.Path {
		case "/gateway/xg-agg-pc/user/checkUserAndGetUserLevel":
			return 200, `{"code":"0","data":{"loginLevels":[{"levelNo":"XS","units":[{"unitType":2,"unitNo":"419"}]}]}}`
		case "/gateway/xg-agg-pc/user/enterHall":
			return 200, `{"code":"0","data":{}}`
		default:
			return handler(req)
		}
	}}
}

func TestPortalRequest_UsesSubAppHeadersAndPaths(t *testing.T) {
	d := newPortalDoer(t, func(req *http.Request) (int, string) {
		return 200, `{"code":"0","data":{"ok":true}}`
	})
	ctx := context.Background()

	if _, err := LeaveConfig(ctx, d, "https://xsgz.sicau.edu.cn", "tok"); err != nil {
		t.Fatal(err)
	}
	r := d.last()
	if !strings.HasSuffix(r.url, "/gateway/zovecenter-saip-xg-app-leave/leaveConfig/queryLeaveConfig") {
		t.Fatalf("请假配置路径不对：%s", r.url)
	}
	wantLeave := map[string]string{
		"H-Zove-Token": "tok", "H-Zove-Source": "20000", "H-Zove-TenantId": "XG",
		"H-Zove-AppKey": "zovecenter-saip-xg-app-leave", "H-Zove-UserLevel": "XS",
	}
	for k, v := range wantLeave {
		if got := r.header.Get(k); got != v {
			t.Errorf("请假请求头 %s=%q，期望 %q", k, got, v)
		}
	}

	if _, err := DayBoarderBatch(ctx, d, "https://xsgz.sicau.edu.cn", "tok"); err != nil {
		t.Fatal(err)
	}
	r = d.last()
	if !strings.HasSuffix(r.url, "/gateway/zovecenter-saip-sg-app-day-boarder/student-apply/batch-list") {
		t.Fatalf("走读批次路径不对：%s", r.url)
	}
	if r.header.Get("H-Zove-Source") != "30000" || r.header.Get("H-Zove-AppKey") != "zovecenter-saip-sg-app-day-boarder" {
		t.Fatalf("走读请求头不对：%v", r.header)
	}

	if _, err := FileQueryResources(ctx, d, "https://xsgz.sicau.edu.cn", "tok", testSignUUID); err != nil {
		t.Fatal(err)
	}
	r = d.last()
	if !strings.Contains(r.url, "/gateway/zovecenter-saip-xg-app-file-look-manage/biz-common/list-group-resource?groupUuid="+testSignUUID) {
		t.Fatalf("文件资源组路径不对：%s", r.url)
	}
	if r.header.Get("H-Zove-AppKey") != "zovecenter-saip-xg-app-file-look-manage" || r.header.Get("H-Zove-Source") != "20000" {
		t.Fatalf("文件查询请求头不对：%v", r.header)
	}
}

func TestPortalService_EntersHallOncePerToken(t *testing.T) {
	toks := &stubTokenSource{toks: []string{"tok"}}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local)
	d := newPortalDoer(t, func(req *http.Request) (int, string) {
		return 200, `{"code":"0","data":{"isOpenApply":1}}`
	})
	svc, err := NewPortalService(PortalServiceOptions{
		Doer: d, Tokens: toks, BaseURL: "https://xsgz.sicau.edu.cn",
		TokenTTL: 10 * time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.LeaveConfig(context.Background(), "u-1"); err != nil {
			t.Fatalf("第 %d 次调用失败：%v", i+1, err)
		}
	}
	if toks.callCount() != 1 {
		t.Fatalf("同一时间窗内 token 应复用，实际换 %d 次", toks.callCount())
	}
	enterCount := 0
	for _, r := range d.reqs {
		if strings.HasSuffix(r.url, "/gateway/xg-agg-pc/user/enterHall") {
			enterCount++
		}
	}
	if enterCount != 1 {
		t.Fatalf("每个新 token 只应 EnterHall 一次，实际 %d 次", enterCount)
	}
}

func TestPortalService_RetriesOnceOn401(t *testing.T) {
	toks := &stubTokenSource{toks: []string{"tok-1", "tok-2"}}
	d := newPortalDoer(t, func(req *http.Request) (int, string) {
		if req.Header.Get("H-Zove-Token") == "tok-1" {
			return 401, `{"code":"401","message":"用户身份验证失败"}`
		}
		return 200, `{"code":"0","data":{"isOpenApply":1}}`
	})
	svc, _ := NewPortalService(PortalServiceOptions{
		Doer: d, Tokens: toks, BaseURL: "https://xsgz.sicau.edu.cn",
	})
	if _, err := svc.LeaveConfig(context.Background(), "u-1"); err != nil {
		t.Fatalf("401 后应换 token 重试成功：%v", err)
	}
	if toks.callCount() != 2 {
		t.Fatalf("应换两次 token（初始 + 401 后），实际 %d", toks.callCount())
	}
}

func TestPortalService_TokenSourceSchoolAuthPassThrough(t *testing.T) {
	d := newPortalDoer(t, func(req *http.Request) (int, string) { return 200, `{"code":"0","data":{}}` })
	svc, _ := NewPortalService(PortalServiceOptions{
		Doer: d, Tokens: &stubTokenSource{err: ErrSchoolAuth}, BaseURL: "https://xsgz.sicau.edu.cn",
	})
	if _, err := svc.DayBoarderBatch(context.Background(), "u-1"); !errors.Is(err, ErrSchoolAuth) {
		t.Fatalf("应透传 ErrSchoolAuth，实际 %v", err)
	}
}

// ── Handler 测试 ──────────────────────────────────────────────────────

func newPortalTestEngine(t *testing.T, d platformDoer) *gin.Engine {
	t.Helper()
	svc, err := NewPortalService(PortalServiceOptions{
		Doer: d, Tokens: &stubTokenSource{toks: []string{"tok"}}, BaseURL: "https://xsgz.sicau.edu.cn",
	})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		if u := c.GetHeader("X-Test-User"); u != "" {
			c.Set(school.CtxUserID, u)
		}
		c.Next()
	})
	RegisterPortal(engine, svc)
	return engine
}

func TestPortalHandler_ReadAndValidation(t *testing.T) {
	d := newPortalDoer(t, func(req *http.Request) (int, string) {
		switch {
		case strings.Contains(req.URL.Path, "student-apply/batch-list"):
			return 200, `{"code":"0","data":{"batchName":"2026-2027学年第一学期在外住宿（走读）申请","batchApplyState":"CAN_APPLY"}}`
		case strings.Contains(req.URL.Path, "leaveInfo/page"):
			return 200, `{"code":"0","data":{"currentPage":1,"pageSize":10,"totalCount":0,"pages":0,"data":[]}}`
		case strings.Contains(req.URL.Path, "student-apply/"+testSignUUID):
			return 200, `{"code":"0","data":{"uuid":"` + testSignUUID + `","applyType":1}}`
		default:
			return 200, `{"code":"0","data":{}}`
		}
	})
	h := newPortalTestEngine(t, d)

	// 无身份 → 401
	req := httptest.NewRequest(http.MethodGet, "/school/xsgz/day-boarder/batch", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无身份应 401，实际 %d", w.Code)
	}

	// 走读当前批次：直接返回上游 data
	req = httptest.NewRequest(http.MethodGet, "/school/xsgz/day-boarder/batch", nil)
	req.Header.Set("X-Test-User", "u-1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "batchApplyState") {
		t.Fatalf("批次读取不对：%d %s", w.Code, w.Body.String())
	}

	// 请假列表
	req = httptest.NewRequest(http.MethodPost, "/school/xsgz/leave/list", strings.NewReader(`{"currentPage":1,"pageSize":10}`))
	req.Header.Set("X-Test-User", "u-1")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"currentPage":1`) {
		t.Fatalf("请假列表读取不对：%d %s", w.Code, w.Body.String())
	}

	// 文件查询详情缺 uuid → 400
	req = httptest.NewRequest(http.MethodPost, "/school/xsgz/file-query/detail", strings.NewReader(`{}`))
	req.Header.Set("X-Test-User", "u-1")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"invalid_params"`) {
		t.Fatalf("缺 uuid 应 400：%d %s", w.Code, w.Body.String())
	}

	// 走读详情非法 uuid → 400，且不出站
	before := d.count()
	req = httptest.NewRequest(http.MethodGet, "/school/xsgz/day-boarder/application?uuid=bad/uuid", nil)
	req.Header.Set("X-Test-User", "u-1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || d.count() != before {
		t.Fatalf("非法 uuid 应 400 且不出站：%d %s", w.Code, w.Body.String())
	}

	// 合法走读详情 → 200
	req = httptest.NewRequest(http.MethodGet, "/school/xsgz/day-boarder/application?uuid="+testSignUUID, nil)
	req.Header.Set("X-Test-User", "u-1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), testSignUUID) {
		t.Fatalf("走读详情不对：%d %s", w.Code, w.Body.String())
	}
}

func TestPortalHandler_WritesAndUpstreamRejected(t *testing.T) {
	var lastPath string
	var mu sync.Mutex
	d := newPortalDoer(t, func(req *http.Request) (int, string) {
		mu.Lock()
		lastPath = req.URL.Path
		mu.Unlock()
		if strings.Contains(req.URL.Path, "leaveInfo/cancelLeave") {
			return 200, `{"code":"10001","message":"不允许撤销"}`
		}
		return 200, `{"code":"0","data":null}`
	})
	h := newPortalTestEngine(t, d)

	// 请假申请：handleType 默认 XS01
	req := httptest.NewRequest(http.MethodPut, "/school/xsgz/leave/apply", strings.NewReader(`{"handleType":"XS01","leaveInfoReqDto":{"uuid":""},"leaveOutInfoReqDto":null}`))
	req.Header.Set("X-Test-User", "u-1")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("请假申请应成功：%d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	if !strings.HasSuffix(lastPath, "/gateway/zovecenter-saip-xg-app-leave/leaveActivity/apply/XS01") {
		t.Fatalf("请假申请转发路径不对：%s", lastPath)
	}
	mu.Unlock()

	// 上游业务拒绝 → 400 request_rejected
	req = httptest.NewRequest(http.MethodPut, "/school/xsgz/leave/cancel", strings.NewReader(`{"uuid":"`+testSignUUID+`"}`))
	req.Header.Set("X-Test-User", "u-1")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"request_rejected"`) || !strings.Contains(w.Body.String(), "不允许撤销") {
		t.Fatalf("上游拒绝应 400 request_rejected：%d %s", w.Code, w.Body.String())
	}
}
