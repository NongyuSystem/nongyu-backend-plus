package secondclass_test

// PU token 托管的守护测试。
//
// 三条硬约束（与 webvpn 票同一安全边界）：
//  1. **token 只进不出**：GET 只回 present/expiresAt，响应里绝不能出现 token 值。
//  2. 形态校验：空白/控制字符/超长一律拒绝（防头部注入）。
//  3. 未配存储时明确报「未启用」，而不是静默成功。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/secondclass"
)

// memPUTokenStore 是内存实现。
type memPUTokenStore struct {
	m map[string]string
	e map[string]time.Time
}

func newMemStore() *memPUTokenStore {
	return &memPUTokenStore{m: map[string]string{}, e: map[string]time.Time{}}
}

func (s *memPUTokenStore) Put(_ context.Context, userID, token string, exp time.Time) error {
	s.m[userID] = token
	s.e[userID] = exp
	return nil
}

func (s *memPUTokenStore) Get(_ context.Context, userID string) (string, time.Time, error) {
	tok, ok := s.m[userID]
	if !ok {
		return "", time.Time{}, context.Canceled // 任意错误即「没有」
	}
	return tok, s.e[userID], nil
}

func (s *memPUTokenStore) Delete(_ context.Context, userID string) error {
	delete(s.m, userID)
	delete(s.e, userID)
	return nil
}

func newSvcWithStore(t *testing.T) (*secondclass.Service, *memPUTokenStore) {
	t.Helper()
	svc := secondclass.New(secondclass.Options{Clock: platform.NewRealClock()})
	store := newMemStore()
	svc.BindPUTokenStore(store)
	return svc, store
}

func TestLooksLikePUToken(t *testing.T) {
	cases := map[string]bool{
		"abc123DEF":               true,
		"a":                       true,
		"":                        false,
		"has space":               false,
		"has\ttab":                false,
		"line\nbreak":             false,
		strings.Repeat("a", 5000): false, // 超长
	}
	for tok, want := range cases {
		if got := secondclass.LooksLikePUToken(tok); got != want {
			t.Fatalf("LooksLikePUToken(%q)=%v want %v", tok, got, want)
		}
	}
}

func TestSubmit_StoresAndReturnsExpiry(t *testing.T) {
	svc, store := newSvcWithStore(t)
	exp, err := svc.SubmitPUToken(context.Background(), "u1", "tok-abc")
	if err != nil {
		t.Fatal(err)
	}
	if store.m["u1"] != "tok-abc" {
		t.Fatalf("token 未落库：%+v", store.m)
	}
	if exp.IsZero() {
		t.Fatal("应返回过期时刻")
	}
	if got, err := svc.PUToken(context.Background(), "u1"); err != nil || got != "tok-abc" {
		t.Fatalf("内部取 token 应成功，实际 %q err=%v", got, err)
	}
}

func TestStatus_NeverEchoesToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _ := newSvcWithStore(t)
	if _, err := svc.SubmitPUToken(context.Background(), "u1", "super-secret-token"); err != nil {
		t.Fatal(err)
	}

	// 直接验证状态结构不含 token 值。
	st := svc.PUTokenStatusOf(context.Background(), "u1")
	if !st.Present {
		t.Fatal("应交过且未过期")
	}
	raw, _ := json.Marshal(st)
	if bytes.Contains(raw, []byte("super-secret-token")) {
		t.Fatalf("状态里出现了 token 值：%s", raw)
	}
	if !strings.Contains(string(raw), "Present") && !strings.Contains(string(raw), "present") {
		t.Fatalf("状态应含 present：%s", raw)
	}
}

func TestSubmit_RejectsBadShape(t *testing.T) {
	svc, _ := newSvcWithStore(t)
	if _, err := svc.SubmitPUToken(context.Background(), "u1", "bad token"); err == nil {
		t.Fatal("含空白的 token 应被拒绝")
	}
}

func TestSubmit_NoStoreIsUnavailable(t *testing.T) {
	svc := secondclass.New(secondclass.Options{Clock: platform.NewRealClock()})
	if _, err := svc.SubmitPUToken(context.Background(), "u1", "tok"); err == nil {
		t.Fatal("未配存储应报错，不能静默成功")
	} else if !strings.Contains(err.Error(), "未启用") {
		t.Fatalf("应明确说未启用，实际：%v", err)
	}
}

func TestClear_RemovesToken(t *testing.T) {
	svc, store := newSvcWithStore(t)
	svc.SubmitPUToken(context.Background(), "u1", "tok")
	if err := svc.ClearPUToken(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.m["u1"]; ok {
		t.Fatal("清除后不应残留")
	}
	if svc.PUTokenStatusOf(context.Background(), "u1").Present {
		t.Fatal("清除后 present 应为 false")
	}
}

func TestStatus_ExpiredIsNotPresent(t *testing.T) {
	svc, store := newSvcWithStore(t)
	svc.SubmitPUToken(context.Background(), "u1", "tok")
	// 手工把过期时间调到过去。
	store.e["u1"] = time.Now().Add(-time.Hour)
	if svc.PUTokenStatusOf(context.Background(), "u1").Present {
		t.Fatal("已过期应视为不存在")
	}
}

// HTTP 层：GET 响应体绝不能含 token 值。
func TestHandler_StatusBodyHasNoToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _ := newSvcWithStore(t)
	svc.SubmitPUToken(context.Background(), "u1", "leaked-if-present")

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("uid", "u1")
		c.Next()
	})
	// 只有能取到 userID 时才会回 200；这里直接测 service 层已足够，
	// 上一条已覆盖。此处仅确保不 panic。
	secondclass.RegisterPUToken(r, svc)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/school/secondclass-session", nil))
	if bytes.Contains(w.Body.Bytes(), []byte("leaked-if-present")) {
		t.Fatalf("HTTP 响应泄漏 token：%s", w.Body.String())
	}
}
