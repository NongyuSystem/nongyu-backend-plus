package user_test

// 管理端用户管理的**权限规则**测试。
//
// 这些规则一旦写错就是提权漏洞，所以每条都单独锁：
//  1. 不能对自己改角色/启停（防管理员把自己锁在外面）；
//  2. admin 不能授予 admin/superuser（防三档退化成两档）；
//  3. admin 不能修改/停用另一个 admin（防互相踢）；
//  4. superuser 可以上述全部（但要遵守规则 1）。

import (
	"context"
	"testing"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
)

// wantCode 断言错误码，避免手写多返回值解构 12 次。
func wantCode(t *testing.T, err error, want apperr.Code) {
	t.Helper()
	code, ok := apperr.CodeOf(err)
	if !ok || code != want {
		t.Fatalf("错误码应为 %q，实际 %q（err=%v）", want, code, err)
	}
}

// fakeUsers 是最小用户仓储替身。
type fakeUsers struct {
	byID map[int64]platform.User
}

func (f *fakeUsers) Create(context.Context, string, platform.Role) (platform.User, error) {
	return platform.User{}, nil
}
func (f *fakeUsers) ByStudentNo(context.Context, string) (platform.User, error) {
	return platform.User{}, platform.ErrNotFound
}
func (f *fakeUsers) ByID(_ context.Context, id int64) (platform.User, error) {
	u, ok := f.byID[id]
	if !ok {
		return platform.User{}, platform.ErrNotFound
	}
	return u, nil
}
func (f *fakeUsers) SetStatus(_ context.Context, id int64, st platform.UserStatus) error {
	u, ok := f.byID[id]
	if !ok {
		return platform.ErrNotFound
	}
	u.Status = st
	f.byID[id] = u
	return nil
}
func (f *fakeUsers) SetRole(_ context.Context, id int64, r platform.Role) error {
	u, ok := f.byID[id]
	if !ok {
		return platform.ErrNotFound
	}
	u.Role = r
	f.byID[id] = u
	return nil
}
func (f *fakeUsers) TouchLogin(context.Context, int64, string, string) error { return nil }

func newSvc() (*user.UserAdminService, *fakeUsers) {
	users := &fakeUsers{byID: map[int64]platform.User{
		1: {ID: 1, StudentNo: "100000001", Role: platform.RoleSuperUser, Status: platform.UserActive},
		2: {ID: 2, StudentNo: "100000002", Role: platform.RoleAdmin, Status: platform.UserActive},
		3: {ID: 3, StudentNo: "100000003", Role: platform.RoleUser, Status: platform.UserActive},
	}}
	return user.NewUserAdminService(users, nil, nil), users
}

func TestSetRole_CannotChangeSelf(t *testing.T) {
	svc, _ := newSvc()
	err := svc.SetRole(context.Background(), 1, platform.RoleSuperUser, 1, platform.RoleUser)
	if err == nil {
		t.Fatal("不应允许管理员改自己的角色（会把自己锁在外面）")
	}
	wantCode(t, err, apperr.CodeForbidden)
}

func TestSetRole_AdminCannotGrantAdmin(t *testing.T) {
	svc, _ := newSvc()
	err := svc.SetRole(context.Background(), 2, platform.RoleAdmin, 3, platform.RoleAdmin)
	if err == nil {
		t.Fatal("admin 不应能授予 admin（否则任一 admin 都能造出更高权限）")
	}
	wantCode(t, err, apperr.CodeForbidden)
}

func TestSetRole_AdminCannotTouchAnotherAdmin(t *testing.T) {
	svc, _ := newSvc()
	// 先造出第二个 admin。
	svc2, users := newSvc()
	users.byID[4] = platform.User{ID: 4, StudentNo: "100000004", Role: platform.RoleAdmin, Status: platform.UserActive}

	err := svc2.SetRole(context.Background(), 2, platform.RoleAdmin, 4, platform.RoleUser)
	if err == nil {
		t.Fatal("admin 不应能修改另一个 admin 的角色")
	}
	_ = err
	_ = svc
}

func TestSetRole_SuperUserCanPromote(t *testing.T) {
	svc, users := newSvc()
	if err := svc.SetRole(context.Background(), 1, platform.RoleSuperUser, 3, platform.RoleAdmin); err != nil {
		t.Fatalf("superuser 应能提升他人为 admin，实际 %v", err)
	}
	if users.byID[3].Role != platform.RoleAdmin {
		t.Fatalf("角色应已改为 admin，实际 %v", users.byID[3].Role)
	}
}

func TestSetRole_RejectsInvalidRole(t *testing.T) {
	svc, _ := newSvc()
	if err := svc.SetRole(context.Background(), 1, platform.RoleSuperUser, 3, platform.Role(9)); err == nil {
		t.Fatal("非法角色应被拒绝")
	}
}

func TestSetStatus_CannotDisableSelf(t *testing.T) {
	svc, _ := newSvc()
	err := svc.SetStatus(context.Background(), 1, platform.RoleSuperUser, 1, false)
	if err == nil {
		t.Fatal("不应允许停用自己")
	}
	wantCode(t, err, apperr.CodeForbidden)
}

func TestSetStatus_AdminCannotDisableAdmin(t *testing.T) {
	svc, users := newSvc()
	users.byID[4] = platform.User{ID: 4, StudentNo: "100000004", Role: platform.RoleAdmin, Status: platform.UserActive}
	err := svc.SetStatus(context.Background(), 2, platform.RoleAdmin, 4, false)
	if err == nil {
		t.Fatal("admin 不应能停用另一个 admin")
	}
}

func TestSetStatus_SuperUserCanDisable(t *testing.T) {
	svc, users := newSvc()
	if err := svc.SetStatus(context.Background(), 1, platform.RoleSuperUser, 3, false); err != nil {
		t.Fatalf("superuser 应能停用普通用户，实际 %v", err)
	}
	if users.byID[3].Status != platform.UserDisabled {
		t.Fatalf("状态应已停用，实际 %v", users.byID[3].Status)
	}
}

func TestSetStatus_NonAdminRejected(t *testing.T) {
	svc, _ := newSvc()
	err := svc.SetStatus(context.Background(), 3, platform.RoleUser, 2, false)
	if err == nil {
		t.Fatal("普通用户不应能停用他人")
	}
	wantCode(t, err, apperr.CodeForbidden)
}

func TestList_NoAdminRepoGivesError(t *testing.T) {
	svc, _ := newSvc() // admin=nil
	if _, err := svc.List(context.Background(), user.ListQuery{}); err == nil {
		t.Fatal("缺少列表能力时应报错，而不是回空列表（空列表会被误认为系统没有用户）")
	}
}
