package app_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"nongyu-backend-plus/internal/app"
	"nongyu-backend-plus/internal/config"
	identitystore "nongyu-backend-plus/internal/identity/store"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/server"
	"os"
	"strings"
	"testing"
	"time"
)

// newAuthedApp 用独立 schema + 真实鉴权密钥装配一个 App，并返回同一个
// schema 下的身份存储（用于造会话），保证 App 与测试看到同一份数据。
func newAuthedApp(t *testing.T, schema string) (*app.App, *identitystore.PGIdentityStore) {
	t.Helper()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("未设置 DATABASE_URL，跳过装配层鉴权集成测试")
	}
	dsn, _ := appTestDSN(t, schema)
	cfg := config.Config{
		Addr: ":0", AppEnv: "test", ShutdownTimeoutSec: 1,
		TicketKey: "test-ticket-key-32-bytes-min!!", HTTPTimeoutSec: 3,
		AuthKey: testAuthKey, RateLimitPerMinute: 600,
		DatabaseURL: dsn,
		HTTPEnforce: false,
	}
	a, err := app.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Shutdown(time.Second) })

	store, err := identitystore.NewPGIdentityStore(identitystore.PGOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("NewPGIdentityStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return a, store
}

const testAuthKey = "test-auth-key-for-401-200-check"

// 无令牌访问受保护端点 → 401。
func TestProtectedEndpoint_NoTokenIs401(t *testing.T) {
	a, _ := newAuthedApp(t, "app_auth_no_token")

	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/identity/me", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌访问 /identity/me 应 401，实际 %d body=%s", w.Code, w.Body.String())
	}
}

// 有效令牌访问受保护端点 → 200（不是 401，也不是 5xx）。
func TestProtectedEndpoint_ValidTokenIs200(t *testing.T) {
	a, store := newAuthedApp(t, "app_auth_valid_token")
	ctx := context.Background()

	u, err := store.Create(ctx, "888100031", platform.RoleUser)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	if err := store.Upsert(ctx, platform.Profile{
		UserID: u.ID, Name: "鉴权检查用户", College: "信息工程学院",
	}); err != nil {
		t.Fatalf("Upsert profile: %v", err)
	}
	now := time.Now()
	sess := platform.Session{
		ID: "app-auth-valid-token-session", UserID: u.ID,
		Scope: platform.ScopeApp, DeviceID: "dev-auth-check",
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	if err := store.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	verifier := server.NewTokenVerifier(testAuthKey, platform.NewRealClock())
	token := verifier.IssueSession(sess.ID, sess.ExpiresAt)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/identity/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	a.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("有效令牌访问 /identity/me 应 200，实际 %d body=%s", w.Code, w.Body.String())
	}
	// 体里应是该用户的画像（不能是空/别人的）
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应：%v", err)
	}
	if got, _ := body["name"].(string); got != "鉴权检查用户" {
		t.Fatalf("响应应为该用户画像，实际 %v", body)
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestAppNew_ProdWithoutAuthKeyRequiresExplicitInsecureSwitch(t *testing.T) {
	base := config.Config{
		Addr: ":0", AppEnv: "prod", ShutdownTimeoutSec: 10,
		TicketKey: "test-key", HTTPTimeoutSec: 5,
		RateLimitPerMinute: 60,
		HTTPEnforce:        false,
	}

	_, err := app.New(base, testLogger())
	if err == nil {
		t.Fatal("prod 下 AUTH_KEY 为空且未开 ALLOW_INSECURE_DEV 时，app.New 必须拒绝")
	}
	if !contains(err.Error(), "AUTH_KEY") {
		t.Fatalf("错误信息应提到 AUTH_KEY，实际 %q", err.Error())
	}

	withSwitch := base
	withSwitch.AllowInsecureDev = true
	a, err := app.New(withSwitch, testLogger())
	if err != nil {
		t.Fatalf("显式开 ALLOW_INSECURE_DEV 后应允许装配，实际 %v", err)
	}
	_ = a
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func serveGet(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// M1：staging + AUTH_KEY 空且未开开关 → 必须拒绝（不能 fail-open）。
func TestAppNew_StagingWithoutAuthKeyIsRejected(t *testing.T) {
	t.Setenv("APP_ENV", "staging")
	t.Setenv("AUTH_KEY", "")
	t.Setenv("ALLOW_INSECURE_DEV", "false")
	t.Setenv("TICKET_KEY", "test-ticket-key-32-bytes-min!!")
	cfg, err := config.Load()
	if err != nil {

		return
	}
	_, err = app.New(cfg, quietLogger())
	if err == nil {
		t.Fatal("staging 下 AUTH_KEY 为空且未开 ALLOW_INSECURE_DEV 时，必须拒绝（fail-closed）")
	}
}

// M2：默认无 .env（APP_ENV=dev、AUTH_KEY 空）时，app.New 必须能起健康检查服务，
// 与 config.go:19 / README 的契约一致。
func TestAppNew_DefaultDevCanStartHealthService(t *testing.T) {

	for _, k := range []string{"APP_ENV", "AUTH_KEY", "ALLOW_INSECURE_DEV", "DATABASE_URL", "REDIS_ADDR", "HTTP_ALLOWLIST"} {
		t.Setenv(k, "")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.AppEnv != "dev" {
		t.Fatalf("默认 AppEnv 应为 dev，实际 %q", cfg.AppEnv)
	}
	a, err := app.New(cfg, quietLogger())
	if err != nil {
		t.Fatalf("默认无 .env 应能起健康检查服务，实际 %v", err)
	}
	defer a.Shutdown(time.Second)

	w := serveGet(a.Handler(), "/healthz")
	if w.Code != 200 {
		t.Fatalf("/healthz 应 200，实际 %d", w.Code)
	}
}

func TestPublicPaths_SingleSourceCoversStatusAndLogin(t *testing.T) {

	for _, p := range []string{"/healthz", "/identity/login", "/identity/login/admin", "/identity/mailcode/send", "/identity/register"} {
		if !server.IsPublicPath(p) {
			t.Fatalf("公开路径 %q 应被 IsPublicPath 认得", p)
		}
	}
	if server.IsPublicPath("/status") {
		t.Fatal("/status 返回内部基础设施状态，不得再是免认证公开路径")
	}
	if server.IsPublicPath("/identity/me") {
		t.Fatal("受保护端点 /identity/me 不得被认作公开路径")
	}
}

func TestAppNew_StatusRequiresAuth(t *testing.T) {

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

	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("/status 应要求已认证身份（401），实际 %d", w.Code)
	}

	probe := httptest.NewRecorder()
	a.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if probe.Code != http.StatusOK {
		t.Fatalf("/healthz 唯一免签探针应仍 200，实际 %d", probe.Code)
	}
}

func TestAppNew_LoginEndpointNotBlockedByAuth(t *testing.T) {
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

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/identity/login", nil)
	req.Header.Set("Content-Type", "application/json")
	a.Handler().ServeHTTP(w, req)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("登录端点不得被全局鉴权拦成 401（公开路径漏判无尾斜杠）")
	}
}

func TestAppNew_UnsignedLoginRejectedWhenAppSignEnabled(t *testing.T) {
	cfg := config.Config{
		Addr: ":0", AppEnv: "test", ShutdownTimeoutSec: 1,
		TicketKey: "test-ticket-key-32-bytes-min!!", HTTPTimeoutSec: 3,
		AuthKey: "test-auth-key", RateLimitPerMinute: 60,
		HTTPEnforce:    false,
		AppSigningKeys: map[string][]byte{"dev": []byte("nongyu-dev-app-sign-key-v1-32b!!")},
	}
	a, err := app.New(cfg, quietLogger())
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Shutdown(time.Second)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/identity/login", nil)
	a.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("配了签名密钥后，未签名登录应 401，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "app_sign_invalid") {
		t.Fatalf("应是请求签名拒绝，不是用户鉴权：%s", w.Body.String())
	}

	probe := httptest.NewRecorder()
	a.Handler().ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if probe.Code != http.StatusOK {
		t.Fatalf("探针仍应免签名，实际 %d", probe.Code)
	}
}
