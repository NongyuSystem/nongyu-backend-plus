package feed

// 回灌刷新判定测试。
//
// 重点覆盖「什么时候该刷新、什么时候不该」——这是最容易写错的地方，
// 写错会导致客户端在不该抓取的时候去抓（打爆上游）或永远不抓（数据一直旧）。

import (
	"context"
	"testing"
	"time"
)

// fakeIngestState 是测试用的内存实现。
type fakeIngestState struct {
	st IngestState
}

func (f *fakeIngestState) Get(context.Context) (IngestState, error) { return f.st, nil }
func (f *fakeIngestState) MarkIngested(_ context.Context, at time.Time) error {
	f.st.LastIngestAt = &at
	f.st.IngestCount++
	return nil
}
func (f *fakeIngestState) MarkOffered(_ context.Context, at time.Time) error {
	f.st.LastOfferAt = &at
	return nil
}
func (f *fakeIngestState) MarkFailed(_ context.Context, at time.Time, reason string) error {
	f.st.LastFailAt = &at
	f.st.LastError = reason
	return nil
}

// fakeRecipes 是测试用的配方提供者。
type fakeRecipes struct {
	calls int
}

func (f *fakeRecipes) RecipeFor(_ context.Context, dataType, _ string) (any, string, int, error) {
	f.calls++
	return map[string]string{"path": "/test/" + dataType}, "tok-" + dataType, 900, nil
}

func newRefreshService() (*Service, *fakeIngestState, *fakeRecipes) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	svc := New(NewMemoryRepo()).WithClock(func() time.Time { return base })
	st := &fakeIngestState{}
	rc := &fakeRecipes{}
	svc = svc.WithIngestState(st).WithRecipes(rc)
	return svc, st, rc
}

// ── 「无条件第一页」判定 ────────────────────────────────────

// TestIsUnconditionalFirstPage 验证只有无任何筛选的第一页才算。
func TestIsUnconditionalFirstPage(t *testing.T) {
	yes := true
	from := time.Now()

	cases := []struct {
		name   string
		q      Query
		cursor string
		want   bool
	}{
		{"空查询", Query{}, "", true},
		{"有 limit 但无其它条件", Query{Limit: 50}, "", true}, // limit 不影响
		{"翻页", Query{}, "cursor123", false},
		{"按来源", Query{Source: SourcePost}, "", false},
		{"按置顶", Query{Pinned: &yes}, "", false},
		{"有时间范围", Query{From: from}, "", false},
		{"有搜索", Query{Keyword: "篮球"}, "", false},
	}

	for _, c := range cases {
		got := IsUnconditionalFirstPage(c.q, c.cursor)
		if got != c.want {
			t.Fatalf("%s：期望 %v，实际 %v", c.name, c.want, got)
		}
	}
}

// TestLimitDoesNotAffectUnconditional 单独强调 limit 不影响判定。
//
// 维护者明确要求：limit 只影响返回条数，不影响「这是不是一次全量首屏请求」。
// 若让 limit 参与，会出现「limit=20 触发回灌、limit=50 不触发」
// 这种同一动作行为不一致的荒谬结果。
func TestLimitDoesNotAffectUnconditional(t *testing.T) {
	for _, limit := range []int{0, 1, 10, 20, 50, 100, 999} {
		if !IsUnconditionalFirstPage(Query{Limit: limit}, "") {
			t.Fatalf("limit=%d 不该影响「无条件」判定", limit)
		}
	}
}

// ── 刷新判定 ────────────────────────────────────────────────

// TestOfferWhenNeverIngested 验证从未回灌过时应下发配方。
func TestOfferWhenNeverIngested(t *testing.T) {
	svc, _, rc := newRefreshService()

	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hint == nil {
		t.Fatal("从未回灌过应下发配方")
	}
	if hint.IngestToken == "" {
		t.Fatal("应带票据")
	}
	if hint.StaleSeconds != -1 {
		t.Fatalf("从未回灌时 staleSeconds 应为 -1，实际 %d", hint.StaleSeconds)
	}
	if hint.Reason == "" {
		t.Fatal("应给出原因")
	}
	// 两次调用：一次列表配方、一次详情配方。
	if rc.calls != 2 {
		t.Fatalf("应调用两次配方提供者（列表 + 详情），实际 %d", rc.calls)
	}
	// 详情配方与票据也要下发
	if hint.DetailIngestToken == "" {
		t.Fatal("应带详情票据")
	}
	if hint.DetailRecipe == nil {
		t.Fatal("应带详情配方")
	}
}

// TestNoOfferWhenFresh 验证数据还新时不下发。
func TestNoOfferWhenFresh(t *testing.T) {
	svc, st, rc := newRefreshService()
	now := svc.Now()
	recent := now.Add(-5 * time.Minute) // 5 分钟前 < staleAfter(10min)
	st.st.LastIngestAt = &recent

	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hint != nil {
		t.Fatal("数据还新时不该下发配方")
	}
	if rc.calls != 0 {
		t.Fatalf("不该调用配方提供者，实际 %d", rc.calls)
	}
}

// TestOfferWhenStale 验证超过阈值时下发。
func TestOfferWhenStale(t *testing.T) {
	svc, st, _ := newRefreshService()
	now := svc.Now()
	old := now.Add(-11 * time.Minute) // 11 分钟 > staleAfter(10min)
	st.st.LastIngestAt = &old

	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hint == nil {
		t.Fatal("数据过期应下发配方")
	}
	if hint.StaleSeconds < 600 {
		t.Fatalf("staleSeconds 应 ≥ 600，实际 %d", hint.StaleSeconds)
	}
}

// TestOfferThrottled 验证刚下发过配方时不重复下发。
//
// 这是防打爆上游的关键：客户端拿了配方却不回灌时，
// 只看 last_ingest_at 会导致每次请求都下发配方。
func TestOfferThrottled(t *testing.T) {
	svc, st, rc := newRefreshService()
	now := svc.Now()
	old := now.Add(-1 * time.Hour)           // 数据很旧
	justOffered := now.Add(-1 * time.Minute) // 1 分钟前刚下发过 < offerThrottle(2min)
	st.st.LastIngestAt = &old
	st.st.LastOfferAt = &justOffered

	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hint != nil {
		t.Fatal("刚下发过配方应被节流")
	}
	if rc.calls != 0 {
		t.Fatalf("被节流时不该调用配方提供者，实际 %d", rc.calls)
	}
}

// TestOfferAfterThrottleExpires 验证节流期过后重新下发。
func TestOfferAfterThrottleExpires(t *testing.T) {
	svc, st, _ := newRefreshService()
	now := svc.Now()
	old := now.Add(-1 * time.Hour)
	offeredLongAgo := now.Add(-3 * time.Minute) // > offerThrottle(2min)
	st.st.LastIngestAt = &old
	st.st.LastOfferAt = &offeredLongAgo

	hint, _ := svc.MaybeOfferRefresh(context.Background(), "570")
	if hint == nil {
		t.Fatal("节流期过后应重新下发")
	}
}

// TestOfferBackoffOnFailure 验证连续失败后进入退避。
//
// 失败退避的目的：客户端回灌一直失败时，不要每 2 分钟就催一次，
// 那会让一个坏掉的客户端持续打上游。
func TestOfferBackoffOnFailure(t *testing.T) {
	svc, st, rc := newRefreshService()
	now := svc.Now()
	old := now.Add(-1 * time.Hour)
	failedRecently := now.Add(-1 * time.Minute) // < failBackoff(15min)
	st.st.LastIngestAt = &old
	st.st.LastFailAt = &failedRecently
	st.st.LastError = "上游 500"

	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hint != nil {
		t.Fatal("失败退避期内不该下发配方")
	}
	if rc.calls != 0 {
		t.Fatalf("退避期内不该调用配方提供者，实际 %d", rc.calls)
	}
}

// TestNoOfferWithoutCapability 验证未装配时静默返回 nil。
func TestNoOfferWithoutCapability(t *testing.T) {
	svc := New(NewMemoryRepo())
	hint, err := svc.MaybeOfferRefresh(context.Background(), "570")
	if err != nil {
		t.Fatalf("未装配时不该报错：%v", err)
	}
	if hint != nil {
		t.Fatal("未装配时不该下发配方")
	}
	if svc.HasRefresh() {
		t.Fatal("未装配时 HasRefresh 应为 false")
	}
}

// ── 回灌成功/失败记录 ───────────────────────────────────────

// TestRecordIngestSuccess 验证成功后更新 last_ingest_at。
func TestRecordIngestSuccess(t *testing.T) {
	svc, st, _ := newRefreshService()
	ctx := context.Background()

	if err := svc.RecordIngestSuccess(ctx); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if st.st.LastIngestAt == nil {
		t.Fatal("应记录 last_ingest_at")
	}
	if st.st.IngestCount != 1 {
		t.Fatalf("应累加计数，实际 %d", st.st.IngestCount)
	}

	// 记录成功后，再判定应认为数据新鲜 → 不下发配方
	hint, _ := svc.MaybeOfferRefresh(ctx, "570")
	if hint != nil {
		t.Fatal("刚回灌成功后不该再下发配方")
	}
}

// TestRecordIngestFailure 验证失败记录。
func TestRecordIngestFailure(t *testing.T) {
	svc, st, _ := newRefreshService()
	ctx := context.Background()

	if err := svc.RecordIngestFailure(ctx, "上游超时"); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if st.st.LastFailAt == nil {
		t.Fatal("应记录 last_fail_at")
	}
	if st.st.LastError != "上游超时" {
		t.Fatalf("应记录错误原因，实际 %q", st.st.LastError)
	}
}

// TestRecordWithoutStateIsNoop 验证未装配时记录是空操作（不 panic）。
func TestRecordWithoutStateIsNoop(t *testing.T) {
	svc := New(NewMemoryRepo())
	ctx := context.Background()
	if err := svc.RecordIngestSuccess(ctx); err != nil {
		t.Fatalf("未装配时不该报错：%v", err)
	}
	if err := svc.RecordIngestFailure(ctx, "x"); err != nil {
		t.Fatalf("未装配时不该报错：%v", err)
	}
}
