package rtconfig_test

// 运行时配置的守护测试。
//
// 重点守三件事：
//  1. **白名单**：不在 Defs 里的 key 一律拒绝——否则运维能手写任意 key 进库，
//     读取方只会忽略，等于静默无效；
//  2. **值校验**：非法值（负数、坏日期）必须拒绝，不能「存进去再说」；
//  3. **缓存与失效**：写入后立刻读到新值，删除后回落到环境变量默认值。

import (
	"context"
	"encoding/json"
	"testing"

	"nongyu-backend-plus/internal/ops/rtconfig"
	rtstore "nongyu-backend-plus/internal/ops/rtconfig/store"
)

func newSvc() (*rtconfig.Service, *rtstore.MemoryRepo) {
	repo := rtstore.NewMemoryRepo()
	svc := rtconfig.New(repo, map[string]json.RawMessage{
		rtconfig.KeyRateLimitPerMinute: json.RawMessage("60"),
		rtconfig.KeySemesterEndDates:   json.RawMessage(`"07-10,01-10"`),
	})
	return svc, repo
}

func TestSet_RejectsUnknownKey(t *testing.T) {
	svc, _ := newSvc()
	// 这是最关键的一条：写进一个读取方不认识的 key 等于静默无效。
	err := svc.Set(context.Background(), "auth_key", json.RawMessage(`"hacked"`), "admin")
	if err == nil {
		t.Fatal("白名单外的 key 必须被拒绝（尤其不能允许写认证密钥）")
	}
}

func TestSet_ValidatesValue(t *testing.T) {
	svc, _ := newSvc()
	cases := []struct {
		key string
		val string
	}{
		{rtconfig.KeyRateLimitPerMinute, "0"},
		{rtconfig.KeyRateLimitPerMinute, "-5"},
		{rtconfig.KeyRateLimitPerMinute, `"abc"`},
		{rtconfig.KeySemesterEndDates, `"13-01"`},
		{rtconfig.KeySemesterEndDates, `"7-1"`},
		{rtconfig.KeySemesterEndDates, `""`},
	}
	for _, c := range cases {
		if err := svc.Set(context.Background(), c.key, json.RawMessage(c.val), "admin"); err == nil {
			t.Fatalf("%s=%s 应被拒绝", c.key, c.val)
		}
	}
}

func TestSet_ThenReadNewValue(t *testing.T) {
	svc, _ := newSvc()
	ctx := context.Background()

	// 改之前是环境变量默认值。
	if got := svc.Int(ctx, rtconfig.KeyRateLimitPerMinute, 1); got != 60 {
		t.Fatalf("初始值应为 env 默认 60，实际 %d", got)
	}
	if err := svc.Set(ctx, rtconfig.KeyRateLimitPerMinute, json.RawMessage("120"), "admin"); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if got := svc.Int(ctx, rtconfig.KeyRateLimitPerMinute, 1); got != 120 {
		t.Fatalf("写入后应立即读到 120，实际 %d", got)
	}
}

func TestReset_FallsBackToEnv(t *testing.T) {
	svc, _ := newSvc()
	ctx := context.Background()
	svc.Set(ctx, rtconfig.KeyRateLimitPerMinute, json.RawMessage("999"), "admin")

	if err := svc.Reset(ctx, rtconfig.KeyRateLimitPerMinute); err != nil {
		t.Fatalf("重置失败：%v", err)
	}
	if got := svc.Int(ctx, rtconfig.KeyRateLimitPerMinute, 1); got != 60 {
		t.Fatalf("重置后应回落到 env 默认 60，实际 %d", got)
	}
}

func TestOnChange_Fires(t *testing.T) {
	svc, _ := newSvc()
	var got int
	svc.OnChange(rtconfig.KeyRateLimitPerMinute, func(raw json.RawMessage) {
		var n int
		json.Unmarshal(raw, &n)
		got = n
	})
	if err := svc.Set(context.Background(), rtconfig.KeyRateLimitPerMinute, json.RawMessage("77"), "admin"); err != nil {
		t.Fatal(err)
	}
	if got != 77 {
		t.Fatalf("变更回调未被触发或值不对，实际 %d", got)
	}
}

func TestItems_MarkFromEnv(t *testing.T) {
	svc, _ := newSvc()
	ctx := context.Background()
	// 只覆盖一项。
	svc.Set(ctx, rtconfig.KeyRateLimitPerMinute, json.RawMessage("88"), "admin")

	items, err := svc.Items(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != len(rtconfig.Defs) {
		t.Fatalf("应列出全部 %d 项可热改配置，实际 %d", len(rtconfig.Defs), len(items))
	}
	for _, it := range items {
		switch it.Key {
		case rtconfig.KeyRateLimitPerMinute:
			if it.FromEnv {
				t.Fatal("已覆盖的项不应标 fromEnv")
			}
			if it.UpdatedBy != "admin" {
				t.Fatalf("应记录操作者，实际 %q", it.UpdatedBy)
			}
		case rtconfig.KeySemesterEndDates:
			if !it.FromEnv {
				t.Fatal("未覆盖的项应标 fromEnv")
			}
		}
	}
	// 顺序必须稳定（管理台列表不能每次刷新换位置）。
	for i := 1; i < len(items); i++ {
		if items[i-1].Key > items[i].Key {
			t.Fatalf("items 应按 key 升序，实际 %s 在 %s 之前", items[i-1].Key, items[i].Key)
		}
	}
}

func TestLoad_PicksUpStoredValues(t *testing.T) {
	repo := rtstore.NewMemoryRepo()
	ctx := context.Background()
	repo.Put(ctx, rtconfig.KeyRateLimitPerMinute, json.RawMessage("150"), "", "seed")

	svc := rtconfig.New(repo, map[string]json.RawMessage{
		rtconfig.KeyRateLimitPerMinute: json.RawMessage("60"),
	})
	if err := svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if got := svc.Int(ctx, rtconfig.KeyRateLimitPerMinute, 1); got != 150 {
		t.Fatalf("启动加载后应读到库里的 150，实际 %d", got)
	}
}
