package identity_test

import (
	"context"
	"fmt"
	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/identity/login"
	"nongyu-backend-plus/internal/platform"
	"sync"
	"testing"
	"time"
)

type l2Clock struct{}

func (l2Clock) Now() time.Time { return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC) }

type l2Users struct{ u platform.User }

func (r l2Users) Create(context.Context, string, platform.Role) (platform.User, error) {
	return r.u, nil
}

func (r l2Users) ByStudentNo(_ context.Context, no string) (platform.User, error) {
	if no == r.u.StudentNo {
		return r.u, nil
	}
	return platform.User{}, platform.ErrNotFound
}

func (r l2Users) ByID(_ context.Context, id int64) (platform.User, error) {
	if id == r.u.ID {
		return r.u, nil
	}
	return platform.User{}, platform.ErrNotFound
}

func (r l2Users) SetStatus(context.Context, int64, platform.UserStatus) error { return nil }

func (r l2Users) SetRole(context.Context, int64, platform.Role) error { return nil }

func (r l2Users) TouchLogin(context.Context, int64, string, string) error { return nil }

type l2Profiles struct{ p platform.Profile }

func (r l2Profiles) Upsert(context.Context, platform.Profile) error { return nil }

func (r l2Profiles) ByUserID(_ context.Context, id int64) (platform.Profile, error) {
	if id == r.p.UserID {
		return r.p, nil
	}
	return platform.Profile{}, platform.ErrNotFound
}

type l2Methods struct{}

func (l2Methods) Bind(_ context.Context, m platform.LoginMethod) (platform.LoginMethod, error) {
	return m, nil
}

func (l2Methods) ByIdentifier(context.Context, platform.LoginMethodKind, string) (platform.LoginMethod, error) {
	return platform.LoginMethod{}, platform.ErrNotFound
}

func (l2Methods) ByUserAndKind(context.Context, int64, platform.LoginMethodKind) (platform.LoginMethod, error) {
	return platform.LoginMethod{}, platform.ErrNotFound
}

func (l2Methods) UpdateSecret(context.Context, int64, platform.LoginMethodKind, []byte) error {
	return nil
}

func (l2Methods) Unbind(context.Context, int64, platform.LoginMethodKind) error { return nil }

// l2Initials 固定返回 ZS，代表"姓名已由拼音库算出"。
type l2Initials struct{}

func (l2Initials) Initials(string) (string, error) { return "ZS", nil }

// TestZZLogic2_IDCardLoginBruteForceable
//
// 断言：对同一学号连续用**错误**的后四位尝试多次后，必须出现 CodeTooManyAttempts。
// 当前实现下永远是 CodeBadCredentials → 本测试 RED，证明可无限爆破。
func TestZZLogic2_IDCardLoginBruteForceable(t *testing.T) {
	ctx := context.Background()
	const studentNo = "202600001"

	svc := login.New(login.Options{
		Users:    l2Users{u: platform.User{ID: 1, StudentNo: studentNo, Role: platform.RoleUser, Status: platform.UserActive}},
		Profiles: l2Profiles{p: platform.Profile{UserID: 1, Name: "张三", IDCardSuffix4: "2614"}},
		Methods:  l2Methods{},
		Clock:    l2Clock{},
		Initials: l2Initials{},
	})

	const attempts = 30
	var last identity.Code
	for i := 0; i < attempts; i++ {

		_, err := svc.LoginByIDCard(ctx, studentNo, "0000", "ZS")
		if err == nil {
			t.Fatalf("第 %d 次：错误后四位竟然登录成功", i+1)
		}
		last = identity.CodeOf(err)
		if last == identity.CodeTooManyAttempts {
			t.Logf("GREEN：第 %d 次失败后触发限流，无法继续爆破", i+1)
			return
		}
	}

	t.Fatalf("RED：对学号 %s 连续 %d 次错误的后四位尝试，每次都是 %q，从未限流/锁定。"+
		"身份证后四位只有 10^4 种可能，攻击者可换 IP 无限重试直到命中并接管账号；"+
		"外层仅「按 IP」全局限流，缺少**按账号**的失败计数与递增延迟。",
		studentNo, attempts, last)
}

type lfClock struct{ t time.Time }

func (c lfClock) Now() time.Time { return c.t }

type lfUsers struct{ u platform.User }

func (r lfUsers) Create(context.Context, string, platform.Role) (platform.User, error) {
	return r.u, nil
}

func (r lfUsers) ByStudentNo(_ context.Context, no string) (platform.User, error) {
	if no == r.u.StudentNo {
		return r.u, nil
	}
	return platform.User{}, platform.ErrNotFound
}

func (r lfUsers) ByID(_ context.Context, id int64) (platform.User, error) {
	if id == r.u.ID {
		return r.u, nil
	}
	return platform.User{}, platform.ErrNotFound
}

func (r lfUsers) SetStatus(context.Context, int64, platform.UserStatus) error { return nil }

func (r lfUsers) SetRole(context.Context, int64, platform.Role) error { return nil }

func (r lfUsers) TouchLogin(context.Context, int64, string, string) error { return nil }

type lfProfiles struct{}

func (lfProfiles) Upsert(context.Context, platform.Profile) error { return nil }

func (lfProfiles) ByUserID(context.Context, int64) (platform.Profile, error) {
	return platform.Profile{}, platform.ErrNotFound
}

// lfMethods 只对 password 方式返回一条「已设置」的记录（用明文当密文，
// 配合下面的 identity Secrets 让 Open 原样返回）。
type lfMethods struct{}

func (lfMethods) Bind(_ context.Context, m platform.LoginMethod) (platform.LoginMethod, error) {
	return m, nil
}

func (lfMethods) ByIdentifier(context.Context, platform.LoginMethodKind, string) (platform.LoginMethod, error) {
	return platform.LoginMethod{}, platform.ErrNotFound
}

func (lfMethods) ByUserAndKind(_ context.Context, _ int64, k platform.LoginMethodKind) (platform.LoginMethod, error) {
	if k == platform.LoginPassword {
		return platform.LoginMethod{Kind: k, SecretSealed: []byte("right-password")}, nil
	}
	return platform.LoginMethod{}, platform.ErrNotFound
}

func (lfMethods) UpdateSecret(context.Context, int64, platform.LoginMethodKind, []byte) error {
	return nil
}

func (lfMethods) Unbind(context.Context, int64, platform.LoginMethodKind) error { return nil }

// lfSecrets 是恒等"加密"：Seal/Open 原样返回，让测试无需真 AES。
type lfSecrets struct{}

func (lfSecrets) Seal(p []byte) ([]byte, error) { return p, nil }

func (lfSecrets) Open(s []byte) ([]byte, error) { return s, nil }

// memCounter 是实现 login.Counter 的内存原子计数器（模拟 Redis 自增）。
// 用它来验证「两个独立 Service 共享同一份计数」= 跨实例。
type memCounter struct {
	mu   sync.Mutex
	data map[string]int64
}

func newMemCounter() *memCounter { return &memCounter{data: map[string]int64{}} }

func (m *memCounter) IncrBy(_ context.Context, key string, delta int64, _ time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] += delta
	return m.data[key], nil
}

func (m *memCounter) Get(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[key], nil
}

// newLoginSvc 构造一个指向固定用户的 login.Service。counter 为 nil 时走进程内兜底。
func newLoginSvc(t *testing.T, studentNo string, counter login.Counter) *login.Service {
	t.Helper()
	return login.New(login.Options{
		Users:       lfUsers{u: platform.User{ID: 1, StudentNo: studentNo, Role: platform.RoleUser, Status: platform.UserActive}},
		Profiles:    lfProfiles{},
		Methods:     lfMethods{},
		Clock:       lfClock{t: time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)},
		PasswordBox: lfSecrets{},
		IDCardBox:   lfSecrets{},
		FailCounter: counter,
	})
}

// TestZZLogic3_PasswordLoginRateLimited 断言农屿账密登录同样有按账号限流。
func TestZZLogic3_PasswordLoginRateLimited(t *testing.T) {
	const studentNo = "202600002"
	svc := newLoginSvc(t, studentNo, nil)
	ctx := context.Background()

	for i := 0; i < 30; i++ {
		_, err := svc.LoginByPassword(ctx, studentNo, "wrong-password")
		if err == nil {
			t.Fatalf("第 %d 次：错误密码竟然登录成功", i+1)
		}
		if identity.CodeOf(err) == identity.CodeTooManyAttempts {
			t.Logf("GREEN：农屿账密第 %d 次失败后触发限流", i+1)
			return
		}
	}
	t.Fatalf("RED：农屿账密连打 30 次错误密码，从未限流——与身份证登录同样的爆破面")
}

// TestZZLogic4_SharedCounterAcrossInstances 断言跨实例共享计数。
func TestZZLogic4_SharedCounterAcrossInstances(t *testing.T) {
	const studentNo = "202600003"
	shared := newMemCounter()
	ctx := context.Background()

	instanceA := newLoginSvc(t, studentNo, shared)
	instanceB := newLoginSvc(t, studentNo, shared)

	for i := 0; i < 5; i++ {
		_, err := instanceA.LoginByPassword(ctx, studentNo, "wrong-password")
		if err == nil {
			t.Fatalf("实例A 第 %d 次：错误密码竟然成功", i+1)
		}
	}

	_, err := instanceB.LoginByPassword(ctx, studentNo, "wrong-password")
	if err == nil {
		t.Fatal("实例B：应已被锁")
	}
	if got := identity.CodeOf(err); got != identity.CodeTooManyAttempts {
		t.Fatalf("RED：实例A 打满 5 次失败后，实例B 仍能继续尝试（返回 %q）。"+
			"说明计数没有跨实例共享——多副本部署时攻击者可在实例间分摊尝试次数。", got)
	}
	t.Logf("GREEN：实例A 打满 5 次失败后，实例B 立即返回 %q —— 计数跨实例共享", identity.CodeTooManyAttempts)

	_ = fmt.Sprint()
}
