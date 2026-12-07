package user_test

// 管理端查用户档案的分档与审计测试。
//
// 守三条（都是安全边界）：
//  1. 普通管理员（role=1）**看不到**身份证、电话、家庭地址等敏感项；
//  2. 超管（role=2）能看到完整身份证号（解密后）；
//  3. 超管实际拿到身份证号时**必须留审计**——否则事后无法追溯谁看了谁的身份证。

import (
	"context"
	"testing"

	"nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
)

// fakeProfiles 是最小画像仓储替身。
type fakeProfiles struct {
	p     platform.Profile
	found bool
}

func (f *fakeProfiles) Upsert(context.Context, platform.Profile) error { return nil }
func (f *fakeProfiles) ByUserID(context.Context, int64) (platform.Profile, error) {
	if !f.found {
		return platform.Profile{}, platform.ErrNotFound
	}
	return f.p, nil
}

// fakeUsers 已由 admin_test.go 定义，这里直接复用它（同包 _test 文件共享）。

func newAdminSvcWithPII(t *testing.T) (*user.UserAdminService, *fakeProfiles, *[]string) {
	t.Helper()
	box := platform.NewAESCipher("test-idcard-key-32-bytes-minimum!")
	sealed, err := box.Seal([]byte("511024200501011234"))
	if err != nil {
		t.Fatalf("加密测试身份证失败：%v", err)
	}
	profiles := &fakeProfiles{
		found: true,
		p: platform.Profile{
			UserID: 7, Name: "张三", College: "信息工程学院", Major: "计算机",
			ClassName: "计科2024-1", Grade: "2024",
			IDCardSealed: sealed, IDCardSuffix4: "1234",
			PersonalPhone: "13800000000", HomeAddress: "四川省雅安市",
			Email: "z@example.com", QQ: "12345",
		},
	}
	var audits []string
	svc := user.NewUserAdminService(&fakeUsers{byID: map[int64]platform.User{}}, nil, profiles).
		WithPII(box, func(action, target string) {
			audits = append(audits, action+"|"+target)
		})
	return svc, profiles, &audits
}

func TestProfileOf_AdminSeesNoPII(t *testing.T) {
	svc, _, audits := newAdminSvcWithPII(t)

	v, err := svc.ProfileOf(context.Background(), 1, platform.RoleAdmin, platform.User{ID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if v.Name != "张三" || v.College != "信息工程学院" {
		t.Fatalf("基础档应有姓名与学院，实际 %+v", v)
	}
	// 敏感项全部必须为空。
	if v.IDCard != "" || v.PersonalPhone != "" || v.HomeAddress != "" ||
		v.Email != "" || v.QQ != "" || v.IDCardSuffix4 != "" {
		t.Fatalf("普通管理员不应看到任何敏感项：%+v", v)
	}
	if len(*audits) != 0 {
		t.Fatalf("普通管理员没看到 PII，不应产生审计：%v", *audits)
	}
}

func TestProfileOf_SuperUserSeesFullIDCard(t *testing.T) {
	svc, _, _ := newAdminSvcWithPII(t)

	v, err := svc.ProfileOf(context.Background(), 1, platform.RoleSuperUser, platform.User{ID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if v.IDCard != "511024200501011234" {
		t.Fatalf("超管应拿到解密后的完整身份证号，实际 %q", v.IDCard)
	}
	if v.PersonalPhone != "13800000000" || v.HomeAddress != "四川省雅安市" {
		t.Fatalf("超管应看到联系方式与地址，实际 %+v", v)
	}
}

func TestProfileOf_SuperUserAccessIsAudited(t *testing.T) {
	svc, _, audits := newAdminSvcWithPII(t)

	if _, err := svc.ProfileOf(context.Background(), 99, platform.RoleSuperUser, platform.User{ID: 7}); err != nil {
		t.Fatal(err)
	}
	if len(*audits) != 1 {
		t.Fatalf("超管查看身份证必须留一条审计，实际 %d 条：%v", len(*audits), *audits)
	}
	// 审计内容要能回答「谁看了谁」。
	if got := (*audits)[0]; got == "" ||
		!contains(got, "admin_view_pii") || !contains(got, "actor:99") || !contains(got, "user:7") {
		t.Fatalf("审计内容不足以追溯：%q", got)
	}
}

func TestProfileOf_NoSealedIDCardExplainsWhy(t *testing.T) {
	svc, profiles, audits := newAdminSvcWithPII(t)
	profiles.p.IDCardSealed = nil

	v, err := svc.ProfileOf(context.Background(), 1, platform.RoleSuperUser, platform.User{ID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if v.IDCard != "" {
		t.Fatalf("没录身份证时不应返回值，实际 %q", v.IDCard)
	}
	if v.IDCardUnavailable == "" {
		t.Fatal("必须说明原因（IDCardUnavailable），否则会被误读成『这个用户没录』")
	}
	if len(*audits) != 0 {
		t.Fatal("没有实际解密出身份证，不应产生 PII 审计")
	}
}

func TestProfileOf_MissingProfileIsNotError(t *testing.T) {
	svc, profiles, _ := newAdminSvcWithPII(t)
	profiles.found = false

	v, err := svc.ProfileOf(context.Background(), 1, platform.RoleSuperUser, platform.User{ID: 7})
	if err != nil {
		t.Fatalf("画像不存在是正常态，不应报错：%v", err)
	}
	if v.Name != "" {
		t.Fatalf("画像不存在时应返回零值，实际 %+v", v)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
