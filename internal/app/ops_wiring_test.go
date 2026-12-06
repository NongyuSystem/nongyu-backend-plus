package app_test

// 管理端运维与用户管理端点的装配层验收。
//
// 只锁一件事：**全部需要管理身份**。其中 /admin/users 系列最危险——
// 它们能改角色与启停用户，一旦漏进免认证或普通会话，就是提权入口。

import (
	"net/http"
	"testing"
)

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
	// PATCH 同样不能免认证通过。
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
