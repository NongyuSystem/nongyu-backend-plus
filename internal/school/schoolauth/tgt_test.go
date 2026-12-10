package schoolauth_test

import (
	"context"
	"errors"
	"net/http"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/schoolauth"
	"strings"
	"testing"
	"time"
)

// memTGTStore 是 TicketStore 的内存实现（测试用）。
type memTGTStore struct {
	data map[string]struct {
		sealed []byte
		exp    time.Time
	}
}

func (m *memTGTStore) Put(_ context.Context, userID string, sealed []byte, expiresAt time.Time) error {
	m.data[userID] = struct {
		sealed []byte
		exp    time.Time
	}{sealed, expiresAt}
	return nil
}

func (m *memTGTStore) Get(_ context.Context, userID string) ([]byte, time.Time, error) {
	v, ok := m.data[userID]
	if !ok {
		return nil, time.Time{}, platform.ErrNotFound
	}
	return v.sealed, v.exp, nil
}

func (m *memTGTStore) Delete(_ context.Context, userID string) error {
	delete(m.data, userID)
	return nil
}

func (m *memTGTStore) ListExpiringSoon(_ context.Context, before time.Time, limit int) ([]platform.TicketRef, error) {
	var out []platform.TicketRef
	for id, v := range m.data {
		if limit > 0 && len(out) >= limit {
			break
		}
		if !v.exp.IsZero() && v.exp.Before(before) {
			out = append(out, platform.TicketRef{UserID: id, ExpiresAt: v.exp})
		}
	}
	return out, nil
}

func testBundle(tgt string) schoolauth.TGTBundle {
	return schoolauth.TGTBundle{
		TGT:          tgt,
		CookieHeader: "go-admin-tgt=" + tgt + "; laravel_session=LS; XSRF-TOKEN=XS",
	}
}

// 保存后的整套登录态必须加密（不能明文躺在存储里）。
func TestTGTManager_SaveEncrypts(t *testing.T) {
	store := newMemTGTStore()
	m := newTestManager(t, store, platform.NewMockClock(time.Now()))
	const raw = "201690:TGT:secret-value"
	if err := m.Save(context.Background(), "u1", testBundle(raw)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	sealed, ok := store.data["u1"]
	if !ok {
		t.Fatal("应写入存储")
	}
	if string(sealed.sealed) == raw {
		t.Fatal("tgt 不得明文存储")
	}
	got, _, err := m.Load(context.Background(), "u1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.TGT != raw {
		t.Fatalf("解出 tgt 不符：%q", got.TGT)
	}
}

// 本地有未临期的 tgt 时，直接返回它，不去换票。
func TestTGTManager_EnsureFreshUsesStoredWhenNotExpiring(t *testing.T) {
	store := newMemTGTStore()
	clock := platform.NewMockClock(time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, store, clock)
	ctx := context.Background()

	if err := m.Save(ctx, "u1", testBundle("201690:TGT:stored")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := m.EnsureFresh(ctx, "u1", schoolauth.Credential{})
	if err != nil {
		t.Fatalf("EnsureFresh 应直接用本地 tgt，实际 %v", err)
	}
	if got != "201690:TGT:stored" {
		t.Fatalf("应返回本地 tgt，实际 %q", got)
	}
}

// 本地没有、客户端也没给 → 明确报错（不静默继续）。
func TestTGTManager_EnsureFreshFailsWithoutAnyTGT(t *testing.T) {
	store := newMemTGTStore()
	m := newTestManager(t, store, platform.NewMockClock(time.Now()))
	_, err := m.EnsureFresh(context.Background(), "u1", schoolauth.Credential{})
	if err == nil {
		t.Fatal("既无本地 tgt 又无客户端凭据应报错")
	}
}

// 过期时刻必须按配置的 TTL 写（默认 9 天）。
func TestTGTManager_SaveSetsTTL(t *testing.T) {
	store := newMemTGTStore()
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	m := newTestManager(t, store, platform.NewMockClock(now))
	ctx := context.Background()
	if err := m.Save(ctx, "u1", testBundle("201690:TGT:ttl")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, exp, err := m.Load(ctx, "u1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := now.Add(9 * 24 * time.Hour)
	if !exp.Equal(want) {
		t.Fatalf("过期时刻应为 9 天后（%v），实际 %v", want, exp)
	}
}

// Clear 后本地就没有了。
func TestTGTManager_Clear(t *testing.T) {
	store := newMemTGTStore()
	m := newTestManager(t, store, platform.NewMockClock(time.Now()))
	ctx := context.Background()
	_ = m.Save(ctx, "u1", testBundle("201690:TGT:clear"))
	if err := m.Clear(ctx, "u1"); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, _, err := m.Load(ctx, "u1"); !platform.IsNotFound(err) {
		t.Fatalf("Clear 后应不存在，实际 %v", err)
	}
}

func TestNewTGTManager_RequiresDeps(t *testing.T) {
	cases := []struct {
		name string
		o    schoolauth.TGTManagerOptions
	}{
		{"缺 Store", schoolauth.TGTManagerOptions{Cipher: platform.NewMockCipher("k"), Source: mustJiaowuSource(t)}},
		{"缺 Cipher", schoolauth.TGTManagerOptions{Store: newMemTGTStore(), Source: mustJiaowuSource(t)}},
		{"缺 Source", schoolauth.TGTManagerOptions{Store: newMemTGTStore(), Cipher: platform.NewMockCipher("k")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := schoolauth.NewTGTManager(c.o); err == nil {
				t.Fatal("缺依赖应在构造期报错")
			}
		})
	}
}

var _ = errors.Is

var _ = http.MethodGet

// failDoer 让任何换票尝试都失败——用于证明「不该去换票」的路径。
type failDoer struct{}

func (failDoer) Do(context.Context, *http.Request) (*http.Response, error) {
	return nil, errors.New("测试中不应发起请求")
}

func mustJiaowuSource(t *testing.T) *schoolauth.JiaowuSource {
	t.Helper()
	s, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: failDoer{}})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	return s
}

// 学校侧拒绝换票（业务码非 200）→ 归为「凭据失效」，提示重交。
func TestTGTManager_RefreshCredentialRejectedIsClassified(t *testing.T) {

	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: `{"requestId":"r","code":500,"msg":"未登录","data":""}`},
	}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	m := newManagerWithSource(t, src)

	got, err := m.EnsureFresh(context.Background(), "u1", schoolauth.Credential{})
	if err == nil {
		t.Fatal("学校侧拒绝换票时必须返回错误")
	}

	if !errors.Is(err, schoolauth.ErrCredentialRejected) {
		t.Fatalf("应归类为 ErrCredentialRejected，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "重新交") && !strings.Contains(err.Error(), "重交") {
		t.Fatalf("凭据失效必须提示重交，实际 %q", err.Error())
	}
	_ = got
}

// 缺配套 cookie → 归为「数据/代码 bug」，与凭据失效可区分。
func TestTGTManager_RefreshMissingCookieIsClassifiedSeparately(t *testing.T) {
	m := newManagerWithSource(t, mustJiaowuSource(t))
	ctx := context.Background()

	if err := m.Save(ctx, "u2", schoolauth.TGTBundle{TGT: "201690:TGT:ONLY"}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	_, err := m.EnsureFresh(ctx, "u2", schoolauth.Credential{})
	if err == nil {
		t.Fatal("缺 cookie 时续期必须失败")
	}
	if !errors.Is(err, schoolauth.ErrMissingCookie) {
		t.Fatalf("应归类为 ErrMissingCookie，实际 %v", err)
	}

	if errors.Is(err, schoolauth.ErrCredentialRejected) {
		t.Fatal("缺 cookie 不应被归为凭据失效（那是代码/数据 bug，不是用户要重登）")
	}
}

// helper：构造一个「本地有完整记录、已临期」的 manager，便于强制走续期分支。
func newManagerWithSource(t *testing.T, src *schoolauth.JiaowuSource) *schoolauth.TGTManager {
	t.Helper()
	store := newMemTGTStore()
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	m, err := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:         store,
		Cipher:        platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source:        src,
		Clock:         platform.NewMockClock(now),
		TTL:           24 * time.Hour,
		RefreshBefore: 25 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewTGTManager: %v", err)
	}

	if err := m.Save(context.Background(), "u1", testBundle("201690:TGT:OLD")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return m
}

// 保管对象必须同时带 tgt 与整套 cookie，且解密后逐字还原。
func TestTGTManager_SaveLoadKeepsFullCookieHeader(t *testing.T) {
	store := newMemTGTStore()
	m, _ := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:  store,
		Cipher: platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source: mustJiaowuSource(t),
		Clock:  platform.NewMockClock(time.Now()),
	})
	ctx := context.Background()
	bundle := schoolauth.TGTBundle{
		TGT:          "201690:TGT:abc",
		CookieHeader: "go-admin-tgt=201690:TGT:abc; laravel_session=LS; XSRF-TOKEN=XS",
	}
	if err := m.Save(ctx, "u1", bundle); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, _, err := m.Load(ctx, "u1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.TGT != bundle.TGT || got.CookieHeader != bundle.CookieHeader {
		t.Fatalf("保管内容不符：%+v", got)
	}
}

// 只存 tgt、不带配套 cookie 的记录，续期必须给出可识别的原因（别静默当成功）。
func TestTGTManager_RefreshWithoutCookieHeaderFailsClearly(t *testing.T) {
	store := newMemTGTStore()

	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	clock := platform.NewMockClock(now)
	m, _ := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:         store,
		Cipher:        platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source:        mustJiaowuSource(t),
		Clock:         clock,
		TTL:           24 * time.Hour,
		RefreshBefore: 25 * time.Hour,
	})
	ctx := context.Background()

	if err := m.Save(ctx, "u1", schoolauth.TGTBundle{TGT: "201690:TGT:only"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, err := m.EnsureFresh(ctx, "u1", schoolauth.Credential{})
	if err == nil {
		t.Fatal("缺配套 cookie 的续期应失败并给出可识别原因")
	}

	if !errors.Is(err, schoolauth.ErrMissingCookie) {
		t.Fatalf("缺 cookie 应归类为 ErrMissingCookie，实际 %v", err)
	}
}

func TestTGTManager_RefreshFailureKeepsRealCause(t *testing.T) {

	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: failDoer{}})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	store := newMemTGTStore()
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	m, err := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:         store,
		Cipher:        platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source:        src,
		Clock:         platform.NewMockClock(now),
		TTL:           24 * time.Hour,
		RefreshBefore: 25 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewTGTManager: %v", err)
	}
	ctx := context.Background()

	if err := m.Save(ctx, "u1", testBundle("201690:TGT:OLD")); err != nil {
		t.Fatalf("Save: %v", err)
	}

	_, err = m.EnsureFresh(ctx, "u1", schoolauth.Credential{})
	if err == nil {
		t.Fatal("换票失败时必须返回错误")
	}

	if !strings.Contains(err.Error(), "续期失败") {
		t.Fatalf("错误应保留续期失败原因，实际 %q", err.Error())
	}
	if strings.Contains(err.Error(), "没有可用的 tgt") {
		t.Fatalf("本地明明有记录，不得误报没有可用的 tgt，实际 %q", err.Error())
	}
}

func TestTGTManager_RefreshInfraFailureNotMislabelledAsCredentialIssue(t *testing.T) {

	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: failDoer{}})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	m := newManagerWithSource(t, src)

	_, err = m.EnsureFresh(context.Background(), "u1", schoolauth.Credential{})
	if err == nil {
		t.Fatal("网络故障时续期必须失败")
	}

	if errors.Is(err, schoolauth.ErrCredentialRejected) {
		t.Fatalf("网络故障不得标成凭据失效（会误导用户去重登），实际 %v", err)
	}

	if !strings.Contains(err.Error(), "基础设施") {
		t.Fatalf("应提示基础设施问题，实际 %q", err.Error())
	}
}

func TestTGTManager_RefreshWithFullCookieHeaderSucceeds(t *testing.T) {

	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {
			body: encryptForTest(t, "req-tgt-refresh", `{"st":"ST:FAKE","tgt":"201690:TGT:NEW"}`),
		},
	}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}

	store := newMemTGTStore()
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	m, err := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:         store,
		Cipher:        platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source:        src,
		Clock:         platform.NewMockClock(now),
		TTL:           24 * time.Hour,
		RefreshBefore: 25 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewTGTManager: %v", err)
	}
	ctx := context.Background()

	old := "201690:TGT:OLD"
	full := "go-admin-tgt=" + old + "; laravel_session=LS; XSRF-TOKEN=XS"
	if err := m.Save(ctx, "u1", schoolauth.TGTBundle{TGT: old, CookieHeader: full}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := m.EnsureFresh(ctx, "u1", schoolauth.Credential{})
	if err != nil {
		t.Fatalf("存整套 cookie 时续期应成功，实际 %v", err)
	}
	if got != "201690:TGT:NEW" {
		t.Fatalf("应返回新 tgt，实际 %q", got)
	}

	if len(d.requests) == 0 {
		t.Fatal("应发出换票请求")
	}
	ck := d.requests[0].cookie
	for _, want := range []string{"go-admin-tgt=", "laravel_session=LS", "XSRF-TOKEN=XS"} {
		if !containsStr(ck, want) {
			t.Fatalf("换票请求应带 %s，实际 Cookie=%q", want, ck)
		}
	}

	stored, _, err := m.Load(ctx, "u1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.TGT != "201690:TGT:NEW" {
		t.Fatalf("应滚动保存新 tgt，实际 %q", stored.TGT)
	}
	if !containsStr(stored.CookieHeader, "laravel_session=LS") {
		t.Fatalf("配套 cookie 应保留，实际 %q", stored.CookieHeader)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestTGTManager_SaveRejectsNonTGT(t *testing.T) {
	cases := []struct {
		name string
		tgt  string
		ok   bool
	}{

		{"合法 tgt", "201690:TGT:FAKE-not-a-real-ticket-0000000000000000=", true},
		{"合法 tgt（短些）", "201690:TGT:abc123", true},

		{"重定向 HTML", `<a href="https://webvpn.sicau.edu.cn/login">Found</a>.`, false},
		{"JSON 错误响应", `{"code":500,"msg":"未登录"}`, false},
		{"空串", "", false},
		{"全空白", "   ", false},
		{"太短", "t", false},
		{"无冒号", "abcdefghij", false},
		{"含空格", "201690:TGT:abc 123", false},
		{"含换行", "201690:TGT:abc\n123", false},
		{"超长", "201690:TGT:" + strings.Repeat("a", 600), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t, newMemTGTStore(), platform.NewMockClock(time.Now()))
			err := m.Save(context.Background(), "u1", schoolauth.TGTBundle{TGT: tc.tgt})
			if tc.ok && err != nil {
				t.Fatalf("应接受，实际被拒: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("应拒绝，实际通过")
			}
		})
	}
}

// 错误信息必须能指向真实原因（出现「重定向 HTML」提示），否则排障还是摸黑。
func TestTGTManager_SaveErrorHintsHTML(t *testing.T) {
	m := newTestManager(t, newMemTGTStore(), platform.NewMockClock(time.Now()))
	err := m.Save(context.Background(), "u1", schoolauth.TGTBundle{
		TGT: `<a href="https://webvpn.sicau.edu.cn/login">Found</a>.`,
	})
	if err == nil {
		t.Fatal("应拒绝")
	}
	if !strings.Contains(err.Error(), "重定向 HTML") {
		t.Fatalf("错误信息应提示重定向 HTML，实际：%v", err)
	}
}

// 合法 tgt 必须能正常保存并读回（校验不能把正常路径也挡掉）。
func TestTGTManager_SaveAcceptsAndRoundTrips(t *testing.T) {
	m := newTestManager(t, newMemTGTStore(), platform.NewMockClock(time.Now()))

	tgt := "201690:TGT:FAKE-roundtrip-sample-1111111111111111="
	if err := m.Save(context.Background(), "u1", schoolauth.TGTBundle{TGT: tgt}); err != nil {
		t.Fatalf("合法 tgt 应被接受: %v", err)
	}
	got, _, err := m.Load(context.Background(), "u1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.TGT != tgt {
		t.Fatalf("往返失真: want %q got %q", tgt, got.TGT)
	}
}
