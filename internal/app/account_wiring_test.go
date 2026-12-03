package app_test

// 身份域「账号自助管理」端点的装配层验收。
//
// 只锁一件事：**除 unfreeze 外，全部端点无令牌一律 401**。
// 其中 /identity/me 注销、/identity/freeze 冻结、/identity/devices 设备列表
// 是最高风险的三条——它们一旦漏进公开清单，就等于任何人可以注销或冻结
// 任意用户、或枚举别人的登录设备。
//
// 这类 bug 只在「有会话时也放行」的情况下才被发现，所以断言的是
// 「无令牌 ≠ 2xx」，而不是「返回 401 且 body 里写着 unauthorized」。

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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
	// 空请求体必须被拒，不能因为「没有凭据」而放行。
	if w.Code >= 200 && w.Code < 300 {
		t.Fatalf("空凭据的解冻请求必须失败，实际 %d body=%s", w.Code, w.Body.String())
	}
}
