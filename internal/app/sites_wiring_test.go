package app_test

// 校内网站域的装配层 HTTP 验收。
// 三条 App 侧只读端点无令牌一律 401（已挂载且受保护），
// 管理端 CRUD 也不得免认证成功。

import (
	"net/http"
	"testing"
)

func TestSitesRoutes_RequireAuth(t *testing.T) {
	a := newReleaseTestApp(t)
	for _, p := range []string{
		"/school/sites",
		"/school/sites/1/cookies",
		"/school/sites/1/webvpn",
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
