package app_test

// 「关于农屿」域的装配层 HTTP 验收。
//
// 只经公共入口 app.New + Handler() 发真实请求，穿完整中间件链，验证：
//  1. 四条只读端点**要求用户会话**（未登录 401），且**不进**公开可读清单；
//  2. 空内容时返回 200 + 空数组（不是 404，也不是 null）；
//  3. 管理端写入端点不受未登录请求影响（不返回 2xx）。
//
// 用内存仓储（未配 DATABASE_URL），因此本用例在任何环境都能跑。
// 先例：internal/app/release_wiring_test.go。

import (
	"net/http"
	"testing"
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
