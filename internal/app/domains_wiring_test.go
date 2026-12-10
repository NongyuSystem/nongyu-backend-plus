package app_test

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"io"
	"net/http"
	"net/http/httptest"
	"nongyu-backend-plus/internal/app"
	"nongyu-backend-plus/internal/app/httpserver"
	"nongyu-backend-plus/internal/config"
	"testing"
	"time"
)

func TestAbout_RoutesRequireAuth(t *testing.T) {
	a := newReleaseTestApp(t)
	paths := []string{
		"/about/history?applicationId=com.nongyu.app",
		"/about/honors",
		"/about/contributors",
		"/about/agreements",
	}
	for _, p := range paths {
		w := serveGet(a.Handler(), p)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s 无令牌应 401，实际 %d body=%s", p, w.Code, w.Body.String())
		}
	}
}

// 未登录访问管理端写入端点不得成功。
//
// 无身份域时不挂载 adminGroup，因此这里只要求「不是 2xx」。
func TestAbout_AdminEndpointsRequireAdmin(t *testing.T) {
	a := newReleaseTestApp(t)
	w := serveGet(a.Handler(), "/admin/about/history")
	if w.Code >= 200 && w.Code < 300 {
		t.Fatalf("GET /admin/about/history 不得免认证成功，实际 %d body=%s", w.Code, w.Body.String())
	}
}

// 公开可读清单（空清单口径）必须仍然不包含本域：内容要登录才可见。
//
// 一旦有人把 /about 加进 publicReadablePaths，「所有业务都要认证」的
// 全仓口径就被静默破坏了，而上面的 401 用例在有会话时同样会通过。
func TestAbout_NotInPublicReadablePaths(t *testing.T) {
	a := newReleaseTestApp(t)
	w := serveGet(a.Handler(), "/about/agreements")
	if w.Code == http.StatusOK {
		t.Fatalf("未登录读到协议条款，说明本域被放进了公开可读清单（%d）", w.Code)
	}
}

// serveMethod 发一个任意方法的无请求体请求。
//
// 本包已有一个 serveGet（auth_env_test.go），它只发 GET；账号管理里
// 注销/踢设备是 DELETE、绑定与改密是 POST，所以这里补一个通用的。
func serveMethod(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestAccountRoutes_RequireAuth(t *testing.T) {
	a := newReleaseTestApp(t)

	type probe struct{ method, path string }
	probes := []probe{
		{http.MethodGet, "/identity/devices"},
		{http.MethodDelete, "/identity/devices"},
		{http.MethodDelete, "/identity/devices/some-session-id"},
		{http.MethodPost, "/identity/email/bind/code"},
		{http.MethodPost, "/identity/email/bind"},
		{http.MethodPost, "/identity/password/change"},
		{http.MethodPost, "/identity/freeze"},
		{http.MethodDelete, "/identity/me"},
	}
	for _, p := range probes {
		w := serveMethod(a.Handler(), p.method, p.path)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 无令牌应 401，实际 %d body=%s",
				p.method, p.path, w.Code, w.Body.String())
		}
	}
}

// 解冻是唯一**允许**无会话调用的：账号冻结后全部会话已吊销，用户手上没有令牌。
// 它靠请求体里的「学号 + 密码」证明身份。
//
// 这里锁的是「它不是 401」——如果哪天有人把它加进了需要会话的路由组，
// 冻结就会变成不可逆操作，而这一点很难在人工测试里发现。
func TestUnfreeze_DoesNotRequireSessionButRequiresCredentials(t *testing.T) {
	a := newReleaseTestApp(t)
	w := serveMethod(a.Handler(), http.MethodPost, "/identity/unfreeze")
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("解冻不应要求会话（冻结后用户没有令牌），实际 401 body=%s", w.Body.String())
	}

	if w.Code >= 200 && w.Code < 300 {
		t.Fatalf("空凭据的解冻请求必须失败，实际 %d body=%s", w.Code, w.Body.String())
	}
}

func TestUserAdminRoutes_RequireAdmin(t *testing.T) {
	a := newReleaseTestApp(t)
	for _, p := range []string{
		"/admin/users",
		"/admin/users/1",
	} {
		w := serveGet(a.Handler(), p)
		if w.Code == http.StatusOK {
			t.Fatalf("GET %s 不得免认证成功，实际 %d", p, w.Code)
		}
	}

	for _, p := range []string{
		"/admin/users/1/role",
		"/admin/users/1/status",
	} {
		w := serveMethod(a.Handler(), http.MethodPatch, p)
		if w.Code >= 200 && w.Code < 300 {
			t.Fatalf("PATCH %s 不得免认证成功，实际 %d", p, w.Code)
		}
	}
}

func TestOpsRoutes_RequireAdmin(t *testing.T) {
	a := newReleaseTestApp(t)
	for _, p := range []string{
		"/admin/ops/audit",
		"/admin/ops/audit/stats",
		"/admin/ops/config",
	} {
		w := serveGet(a.Handler(), p)
		if w.Code == http.StatusOK {
			t.Fatalf("GET %s 不得免认证成功，实际 %d", p, w.Code)
		}
	}
}

func newReleaseTestApp(t *testing.T) *app.App {
	t.Helper()
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard

	cfg := config.Config{
		Addr: ":0", AppEnv: "test", ShutdownTimeoutSec: 1,
		TicketKey: "test-ticket-key-32-bytes-min!!", HTTPTimeoutSec: 3,
		AuthKey: "test-auth-key", RateLimitPerMinute: 60,
		HTTPEnforce: false,
	}
	a, err := app.New(cfg, quietLogger())
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Shutdown(time.Second) })
	return a
}

// 三个只读端点都必须要求会话：未登录一律 401。
func TestRelease_RoutesRequireAuth(t *testing.T) {
	a := newReleaseTestApp(t)
	paths := []string{
		"/releases/android/latest?applicationId=com.nongyu.app",
		"/releases/android/latest/pack?applicationId=com.nongyu.app",
		"/releases/android/10402/pack?applicationId=com.nongyu.app",
	}
	for _, p := range paths {
		w := serveGet(a.Handler(), p)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s 无令牌应 401，实际 %d body=%s", p, w.Code, w.Body.String())
		}
	}
}

// 路径不得进公开可读清单——用一个**不存在**的应用探测也没用，
// 必须先被认证拦住；这里另外断言 401 是 JSON 错误体而不是空白。
func TestRelease_UnauthorizedIsJSONEnvelope(t *testing.T) {
	a := newReleaseTestApp(t)
	w := serveGet(a.Handler(), "/releases/android/latest?applicationId=com.nongyu.app")
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("401 响应不是合法 JSON：%v body=%q", err, w.Body.String())
	}
	if body["code"] != "unauthorized" {
		t.Fatalf("401 错误码应是 unauthorized，得到 %v", body["code"])
	}
}

// 管理端上传是写入口，不得被任何公开前缀顺带豁免。
// 无身份域时不挂载 adminGroup，因此这里只要求「不是 2xx」。
func TestRelease_AdminUploadIsNotPublic(t *testing.T) {
	a := newReleaseTestApp(t)
	req := httptest.NewRequest(http.MethodPost, "/admin/releases", nil)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code >= 200 && rec.Code < 300 {
		t.Fatalf("POST /admin/releases 不得免认证成功，实际 %d", rec.Code)
	}
}

// 三个只读端点都是 GET/HEAD；POST 到只读路径不应成功。
func TestRelease_ReadOnlyPathsRejectPost(t *testing.T) {
	a := newReleaseTestApp(t)
	for _, p := range []string{
		"/releases/android/latest",
		"/releases/android/latest/pack",
		"/releases/android/10402/pack",
	} {
		req := httptest.NewRequest(http.MethodPost, p, nil)
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code >= 200 && rec.Code < 300 {
			t.Fatalf("POST %s 不应成功，实际 %d", p, rec.Code)
		}
	}
}

func TestSitesRoutes_RequireAuth(t *testing.T) {
	a := newReleaseTestApp(t)
	for _, p := range []string{
		"/school/sites",
		"/school/sites/1/cookies",
	} {
		w := serveGet(a.Handler(), p)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s 无令牌应 401，实际 %d body=%s", p, w.Code, w.Body.String())
		}
	}
}

func TestSitesAdminRoutes_RequireAdmin(t *testing.T) {
	a := newReleaseTestApp(t)
	w := serveGet(a.Handler(), "/admin/school/sites")
	if w.Code >= 200 && w.Code < 300 {
		t.Fatalf("GET /admin/school/sites 不得免认证成功，实际 %d", w.Code)
	}
}

func TestAppNew_SkinRoutesRequireAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard

	cfg := config.Config{
		Addr: ":0", AppEnv: "test", ShutdownTimeoutSec: 1,
		TicketKey: "test-ticket-key-32-bytes-min!!", HTTPTimeoutSec: 3,
		AuthKey: "test-auth-key", RateLimitPerMinute: 60,
		HTTPEnforce: false,
	}
	a, err := app.New(cfg, quietLogger())
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Shutdown(time.Second)

	w := serveGet(a.Handler(), "/skins/current")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("GET /skins/current 无令牌应 401，实际 %d body=%s", w.Code, w.Body.String())
	}

	w = serveGet(a.Handler(), "/skins/nope/1.0.0/pack")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("下载包无令牌应 401，实际 %d body=%s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/skins", nil)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code >= 200 && rec.Code < 300 {
		t.Fatalf("POST /admin/skins 不得免认证成功，实际 %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/skins/current", nil)
	rec = httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code >= 200 && rec.Code < 300 {
		t.Fatalf("POST /skins/current 不应存在，实际 %d", rec.Code)
	}

	// 5) 响应是合法 JSON 错误体（unauthorized），不是空响应或 500。
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("401 响应不是合法 JSON：%v", err)
	}
}

func TestStatusEndpoint_ReportsRealDependencyState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard

	probe := httpserver.StatusProbe{
		Postgres: func() bool { return false },
		Redis:    func() bool { return true },
		Breaker:  func() string { return "closed" },
		Storage:  func() string { return "postgres" },
	}
	r := gin.New()
	httpserver.RegisterStatus(r, probe)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/status 应 200，实际 %d", w.Code)
	}
	var body httpserver.StatusReport
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败：%v", err)
	}
	if body.Postgres != "down" {
		t.Fatalf("Postgres 不可达时应报 down，实际 %q", body.Postgres)
	}
	if body.Redis != "up" {
		t.Fatalf("Redis 可达时应报 up，实际 %q", body.Redis)
	}
	if body.Breaker != "closed" {
		t.Fatalf("熔断器状态应如实上报，实际 %q", body.Breaker)
	}
	if body.Process != "up" {
		t.Fatalf("进程存活应恒为 up，实际 %q", body.Process)
	}
}
