package user_test

// 学籍档案并入用户详情的守护测试。
//
// 守三条：
//  1. 超管能拿到 school 同步的完整学籍档案；
//  2. 普通管理员拿不到（返回 nil，且不去读库）；
//  3. 用户还没同步过档案时返回 nil 而不是报错（正常态）。

import (
	"context"
	"errors"
	"testing"

	"nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
)

// fakeStudentProfile 是学籍档案读取替身。
type fakeStudentProfile struct {
	profile any
	missing bool
	err     error
	calls   int
}

func (f *fakeStudentProfile) FullStudentProfile(context.Context, string) (any, bool, error) {
	f.calls++
	return f.profile, f.missing, f.err
}

func newXsgzSvc(t *testing.T, reader *fakeStudentProfile) *user.UserAdminService {
	t.Helper()
	return user.NewUserAdminService(&fakeUsers{byID: map[int64]platform.User{}}, nil, &fakeProfiles{found: false}).
		WithStudentProfileReader(reader)
}

func TestFullStudentProfile_SuperUserGetsIt(t *testing.T) {
	reader := &fakeStudentProfile{profile: &user.StudentProfileView{
		StudentNo: "202502204", OneCardNo: "123", DormAddress: "A栋",
	}}
	var audits []string
	svc := newXsgzSvc(t, reader)
	svc.WithPII(platform.NewAESCipher("test-key-32-bytes-minimum-abcdefg!"),
		func(action, target string) { audits = append(audits, action) })

	got, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleSuperUser, "202502204")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("超管应拿到学籍档案")
	}
	if len(audits) != 1 || audits[0] != "admin_view_xsgz" {
		t.Fatalf("读学籍档案必须留审计，实际 %v", audits)
	}
}

func TestFullStudentProfile_AdminGetsNothing(t *testing.T) {
	reader := &fakeStudentProfile{profile: &user.StudentProfileView{StudentNo: "x"}}
	svc := newXsgzSvc(t, reader)

	got, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleAdmin, "202502204")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("普通管理员不应拿到学籍档案，实际 %+v", got)
	}
	if reader.calls != 0 {
		t.Fatal("普通管理员请求不应触发读库（避免用有无来探测账号状态）")
	}
}

func TestFullStudentProfile_NotSyncedIsNotError(t *testing.T) {
	reader := &fakeStudentProfile{missing: true}
	svc := newXsgzSvc(t, reader)

	got, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleSuperUser, "202502204")
	if err != nil {
		t.Fatalf("未同步是正常态，不应报错：%v", err)
	}
	if got != nil {
		t.Fatalf("未同步应返回 nil，实际 %+v", got)
	}
}

func TestFullStudentProfile_ReadErrorPropagates(t *testing.T) {
	reader := &fakeStudentProfile{err: errors.New("db down")}
	svc := newXsgzSvc(t, reader)

	if _, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleSuperUser, "202502204"); err == nil {
		t.Fatal("读库失败应向上报错，不能静默当『没有档案』")
	}
}

func TestFullStudentProfile_NoReaderIsNil(t *testing.T) {
	svc := user.NewUserAdminService(&fakeUsers{byID: map[int64]platform.User{}}, nil, &fakeProfiles{found: false})
	got, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleSuperUser, "202502204")
	if err != nil || got != nil {
		t.Fatalf("未注入读取能力时应返回 (nil, nil)，实际 %v / %v", got, err)
	}
}
