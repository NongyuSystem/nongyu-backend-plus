package secondclass_test

// 把托管的 PU token 注入配方的守护测试。
//
// 守四条：
//  1. 有 token 时作为一条 header 注入（与课程表下发 cookies 同形），契约结构不变；
//  2. **没 token 时原样返回**，客户端可继续自己带（向后兼容）；
//  3. **绝不污染全局配方表**——配方是包级共享变量，直接改会让所有人都拿到别人的 token；
//  4. 响应里除了 headers 的那一条，不得再有 token 值（例如 auth.name 不该被替换成值）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/secondclass"
)

// newMemSvc 构造带内存 token 存储的 service。
func newMemSvc(t *testing.T) (*secondclass.Service, *memPUTokenStore) {
	t.Helper()
	svc := secondclass.New(secondclass.Options{Clock: platform.NewRealClock()})
	store := newMemStore()
	svc.BindPUTokenStore(store)
	return svc, store
}

func TestInjectPUToken_AddsHeader(t *testing.T) {
	svc, _ := newMemSvc(t)
	if _, err := svc.SubmitPUToken(context.Background(), "u1", "tok-abc"); err != nil {
		t.Fatal(err)
	}

	base := secondclass.Recipe{
		ID:     "secondclass.act.getActDetail",
		Method: "GET",
		Auth:   secondclass.RecipeAuth{In: "header", Name: "x-access-token", From: "client"},
		Headers: []secondclass.RecipeHeader{
			{Name: "pu-version", Value: "12.10.0"},
		},
	}
	out, injected := svc.InjectPUToken(context.Background(), "u1", base)
	if !injected {
		t.Fatal("有 token 时应注入")
	}

	var found bool
	for _, h := range out.Headers {
		if h.Name == "x-access-token" {
			found = true
			if h.Value != "tok-abc" {
				t.Fatalf("header 值应为 token，实际 %q", h.Value)
			}
		}
	}
	if !found {
		t.Fatalf("应注入 x-access-token，实际 %+v", out.Headers)
	}
	// 原有 header 必须保留。
	if len(out.Headers) != 2 {
		t.Fatalf("应保留原有头 + 新增 1 条，实际 %d 条：%+v", len(out.Headers), out.Headers)
	}
	// auth.from 应改成 server，告诉客户端不用自己带。
	if out.Auth.From != "server" {
		t.Fatalf("auth.from 应为 server，实际 %q", out.Auth.From)
	}
	// auth.Name 仍是头名，绝不能变成 token 值。
	if out.Auth.Name != "x-access-token" {
		t.Fatalf("auth.name 不应被改动，实际 %q", out.Auth.Name)
	}
}

func TestInjectPUToken_NoTokenReturnsOriginal(t *testing.T) {
	svc, _ := newMemSvc(t)
	base := secondclass.Recipe{
		ID:   "secondclass.act.getActDetail",
		Auth: secondclass.RecipeAuth{In: "header", Name: "x-access-token", From: "client"},
		Headers: []secondclass.RecipeHeader{
			{Name: "pu-version", Value: "12.10.0"},
		},
	}
	out, injected := svc.InjectPUToken(context.Background(), "u1", base)
	if injected {
		t.Fatal("没 token 时不应注入")
	}
	if len(out.Headers) != 1 || out.Headers[0].Name != "pu-version" {
		t.Fatalf("没 token 时应原样返回，实际 %+v", out.Headers)
	}
	// from 保持 client：客户端继续自己带。
	if out.Auth.From != "client" {
		t.Fatalf("没 token 时 auth.from 应保持 client，实际 %q", out.Auth.From)
	}
}

// sharedRecipe 取一条真实的读配方（RecipeFor 返回的是包级共享值）。
func sharedRecipe(t *testing.T) secondclass.Recipe {
	t.Helper()
	// 任取一个受控 dataType；RecipeFor 对未知 dt 返回 false。
	if r, ok := secondclass.RecipeFor("course"); ok {
		return r
	}
	if r, ok := secondclass.RecipeFor("grade"); ok {
		return r
	}
	t.Skip("找不到可用的读配方")
	return secondclass.Recipe{}
}

// 最关键的一条：注入不能污染包级共享的配方。
func TestInjectPUToken_DoesNotPolluteSharedRecipe(t *testing.T) {
	svc, _ := newMemSvc(t)
	svc.SubmitPUToken(context.Background(), "u1", "secret-token-u1")

	r := sharedRecipe(t)
	origLen := len(r.Headers)

	out, injected := svc.InjectPUToken(context.Background(), "u1", r)
	if !injected {
		t.Fatal("应注入")
	}
	_ = out

	// 再取一次原始配方：必须还是干净的。
	again := sharedRecipe(t)
	if len(again.Headers) != origLen {
		t.Fatalf("全局配方被污染：头数从 %d 变成 %d", origLen, len(again.Headers))
	}
	for _, h := range again.Headers {
		if strings.Contains(h.Value, "secret-token-u1") {
			t.Fatalf("全局配方泄漏了用户 token：%+v", h)
		}
	}
}

// 重复注入不应产生重复的 x-access-token 头。
func TestInjectPUToken_NoDuplicateHeader(t *testing.T) {
	svc, _ := newMemSvc(t)
	svc.SubmitPUToken(context.Background(), "u1", "tok")

	base := secondclass.Recipe{
		Headers: []secondclass.RecipeHeader{
			{Name: "x-access-token", Value: "stale-static-value"},
			{Name: "pu-version", Value: "1"},
		},
		Auth: secondclass.RecipeAuth{Name: "x-access-token", From: "client"},
	}
	out, _ := svc.InjectPUToken(context.Background(), "u1", base)
	n := 0
	for _, h := range out.Headers {
		if h.Name == "x-access-token" {
			n++
			if h.Value != "tok" {
				t.Fatalf("应为托管的 token，实际 %q", h.Value)
			}
		}
	}
	if n != 1 {
		t.Fatalf("x-access-token 应恰好 1 条，实际 %d：%+v", n, out.Headers)
	}
}

// 过期 token 不应注入。
func TestInjectPUToken_ExpiredNotInjected(t *testing.T) {
	svc, store := newMemSvc(t)
	svc.SubmitPUToken(context.Background(), "u1", "tok")
	store.e["u1"] = time.Now().Add(-time.Hour)

	base := secondclass.Recipe{Auth: secondclass.RecipeAuth{From: "client"}}
	if _, injected := svc.InjectPUToken(context.Background(), "u1", base); injected {
		t.Fatal("过期 token 不应注入")
	}
}

// 序列化后的配方里，token 只出现在 headers 的那一条。
func TestInjectPUToken_TokenOnlyInHeader(t *testing.T) {
	svc, _ := newMemSvc(t)
	svc.SubmitPUToken(context.Background(), "u1", "unique-token-xyz")

	base := secondclass.Recipe{
		ID: "x", Method: "GET", Path: "/api/a",
		Auth: secondclass.RecipeAuth{In: "header", Name: "x-access-token", From: "client"},
	}
	out, _ := svc.InjectPUToken(context.Background(), "u1", base)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if c := strings.Count(string(raw), "unique-token-xyz"); c != 1 {
		t.Fatalf("token 应只出现 1 次（在 headers 里），实际 %d 次：%s", c, raw)
	}
}
