package feed

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/school"
)

func TestSourcePriorAndSortMode(t *testing.T) {
	wantPrior := map[SourceType]float64{
		SourceActivity:        1.2,
		SourceSecondclassPost: 1.2,
		SourceAnnouncement:    1.0,
		SourcePost:            0.9,
		SourceAd:              0.2,
		SourceType("unknown"): 1.0,
	}
	for st, want := range wantPrior {
		if got := SourcePrior(st); got != want {
			t.Fatalf("SourcePrior(%q) = %v, want %v", st, got, want)
		}
	}

	if m, ok := ParseSortMode(""); !ok || m != SortRecommend {
		t.Fatalf("空串应默认 recommend，实际 %q ok=%v", m, ok)
	}
	if m, ok := ParseSortMode("recommend"); !ok || m != SortRecommend {
		t.Fatalf("recommend 解析失败：%q ok=%v", m, ok)
	}
	if m, ok := ParseSortMode("hot"); !ok || m != SortHot {
		t.Fatalf("hot 解析失败：%q ok=%v", m, ok)
	}
	if m, ok := ParseSortMode("latest"); !ok || m != SortLatest {
		t.Fatalf("latest 解析失败：%q ok=%v", m, ok)
	}
	if _, ok := ParseSortMode("bogus"); ok {
		t.Fatal("未知 sort 应返回 false")
	}
}

func TestHotCursorCodec(t *testing.T) {
	ts := time.Date(2026, 12, 10, 12, 34, 56, 789000000, time.UTC)
	orig := HotCursor{
		Layer:    int(LayerNormal),
		HotScore: 1.234567890123456,
		FeedAt:   ts,
		ID:       42,
	}
	enc := EncodeHotCursor(orig)
	got, ok := DecodeHotCursor(enc)
	if !ok {
		t.Fatalf("DecodeHotCursor(%q) 失败", enc)
	}
	if got.Layer != orig.Layer ||
		math.Float64bits(got.HotScore) != math.Float64bits(orig.HotScore) ||
		!got.FeedAt.Equal(orig.FeedAt) ||
		got.ID != orig.ID {
		t.Fatalf("往返不一致：got=%+v orig=%+v", got, orig)
	}

	if z, ok := DecodeHotCursor(""); !ok || !z.Zero() {
		t.Fatalf("空串应解为零值，实际 %+v ok=%v", z, ok)
	}
	for _, bad := range []string{"not-base64!!!", "MTIz", EncodeCursor(Cursor{FeedAt: ts, ID: 1})} {
		if _, ok := DecodeHotCursor(bad); ok {
			t.Fatalf("非法热度游标 %q 应解码失败", bad)
		}
	}
}

// TestListHotLayerAndScoreOrder 验证 ListHot：
// LayerPinned / LayerHot 仍置顶，LayerNormal 内按 hotScore 降序，LayerCold 沉底，且跨层翻页不重不漏。
func TestListHotLayerAndScoreOrder(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	svc := New(repo).WithClock(func() time.Time { return base })
	ctx := context.Background()

	// 置顶（很旧，hot_score 很低，但必须在最前）
	pinned, _ := FromAnnouncement(1, "置顶通知", "", true, base.Add(-100*time.Hour), nil)
	if err := svc.Upsert(ctx, pinned); err != nil {
		t.Fatal(err)
	}

	// 即将截止二课帖（LayerHot，必须在 LayerNormal 之前）
	in10 := base.Add(10 * time.Minute)
	urgent, _ := BuildItem(SourceInput{
		SourceType: SourceSecondclassPost, SourceID: 2, Title: "即将截止",
		PublishedAt: base.Add(-48 * time.Hour), SignupEndAt: &in10,
	})
	if err := svc.Upsert(ctx, urgent); err != nil {
		t.Fatal(err)
	}

	// LayerNormal 两条：旧帖高互动 vs 新帖零互动
	oldPopular, _ := FromPost(10, "旧但超热", "", "", "", base.Add(-5*time.Hour))
	if err := svc.Upsert(ctx, oldPopular); err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncMetrics(ctx, SourcePost, 10, content.Metrics{
		Clicks: 500, Likes: 100, Replies: 50, Favorites: 80,
	}); err != nil {
		t.Fatal(err)
	}

	newCold, _ := FromPost(11, "新但零互动", "", "", "", base.Add(-10*time.Minute))
	if err := svc.Upsert(ctx, newCold); err != nil {
		t.Fatal(err)
	}

	// LayerCold（已截止 1 小时）
	over := base.Add(-1 * time.Hour)
	expired, _ := BuildItem(SourceInput{
		SourceType: SourceSecondclassPost, SourceID: 3, Title: "已截止",
		PublishedAt: base.Add(-2 * time.Hour), SignupEndAt: &over,
	})
	if err := svc.Upsert(ctx, expired); err != nil {
		t.Fatal(err)
	}

	page, err := svc.ListHot(ctx, Query{}, "", 10)
	if err != nil {
		t.Fatalf("ListHot 失败：%v", err)
	}
	want := []string{"置顶通知", "即将截止", "旧但超热", "新但零互动", "已截止"}
	if len(page.Items) != len(want) {
		t.Fatalf("应有 %d 条，实际 %d", len(want), len(page.Items))
	}
	for i, w := range want {
		if page.Items[i].Title != w {
			t.Fatalf("第 %d 条应为 %q，实际 %q", i, w, page.Items[i].Title)
		}
	}

	// 按每页 2 条翻完，验证跨层游标不重不漏且顺序一致
	var gotTitles []string
	cursor := ""
	for {
		p, err := svc.ListHot(ctx, Query{}, cursor, 2)
		if err != nil {
			t.Fatalf("翻页失败：%v", err)
		}
		for _, it := range p.Items {
			gotTitles = append(gotTitles, it.Title)
		}
		if !p.HasMore {
			break
		}
		cursor = EncodeHotCursor(p.Next)
	}
	if len(gotTitles) != len(want) {
		t.Fatalf("翻页总条数应为 %d，实际 %d (%v)", len(want), len(gotTitles), gotTitles)
	}
	for i, w := range want {
		if gotTitles[i] != w {
			t.Fatalf("翻页第 %d 条应为 %q，实际 %q", i, w, gotTitles[i])
		}
	}
}

// TestListRecommendAffinityCapAndDiversify 验证：
//  1. 首页按 affinity 轻度加权且封顶 1.5 倍；
//  2. 同来源连续不超过 3 条打散；
//  3. 第 2 页走 ListHot 游标稳定。
func TestListRecommendAffinityCapAndDiversify(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	affRepo := NewMemoryAffinityRepo().WithClock(func() time.Time { return base })
	svc := New(repo).WithClock(func() time.Time { return base }).WithAffinity(AffinityOptions{Repo: affRepo})
	ctx := context.Background()

	// 给 user=42 对 SourcePost 注入超大偏好（ClickScore=100），验证加权封顶 1.5 倍
	if err := affRepo.AddClick(ctx, 42, SourcePost, base, 100.0); err != nil {
		t.Fatal(err)
	}

	// 1) 超高热公告（HotScore=10.0）：即使 post 吃满 1.5 倍（6.0 * 1.5 = 9.0 < 10.0），公告仍排第一
	superAnn, _ := FromAnnouncement(1, "超高热公告", "", false, base.Add(-time.Hour), nil)
	superAnn.HotScore = 10.0
	if err := svc.Upsert(ctx, superAnn); err != nil {
		t.Fatal(err)
	}
	// 2) 中热公告（HotScore=7.0）：会被 HotScore=6.0 的 post 乘 1.5 倍（9.0 > 7.0）反超
	midAnn, _ := FromAnnouncement(2, "中热公告", "", false, base.Add(-time.Hour), nil)
	midAnn.HotScore = 7.0
	if err := svc.Upsert(ctx, midAnn); err != nil {
		t.Fatal(err)
	}
	// 3) 5 条 post（HotScore=6.0..5.6）：乘 1.5 倍后全部高于中热公告，但触发同源打散（连续最多 3 条）
	for i := 0; i < 5; i++ {
		p, _ := FromPost(int64(100+i), "热帖"+string(rune('1'+i)), "", "", "", base.Add(-time.Duration(i+1)*time.Minute))
		p.HotScore = 6.0 - float64(i)*0.1
		if err := svc.Upsert(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	page1, err := svc.ListRecommend(ctx, 42, Query{}, "", 7)
	if err != nil {
		t.Fatalf("ListRecommend 失败：%v", err)
	}
	if len(page1.Items) != 7 {
		t.Fatalf("应返回 7 条，实际 %d", len(page1.Items))
	}
	// 验证封顶 1.5 倍：超高热公告(10.0) 必须排第一（post 6.0*1.5=9.0 不能超过它）
	if page1.Items[0].Title != "超高热公告" {
		t.Fatalf("封顶 1.5 倍下超高热公告应排第 1，实际 %q", page1.Items[0].Title)
	}
	// 验证加权生效：热帖1(6.0*1.5=9.0) 应排在中热公告(7.0) 前面
	if page1.Items[1].Title != "热帖1" {
		t.Fatalf("加权后热帖1应排第 2，实际 %q", page1.Items[1].Title)
	}
	// 验证同源打散：第 2~4 条是热帖1~3，第 5 条必须插入中热公告，不能连续 4 条 post
	if page1.Items[4].Title != "中热公告" {
		t.Fatalf("连续 3 条 post 后应插入中热公告，实际顺序：%v", titlesOf(page1.Items))
	}
	// 检查整页任意位置不存在连续 4 条同 SourceType
	run := 1
	for i := 1; i < len(page1.Items); i++ {
		if page1.Items[i].SourceType == page1.Items[i-1].SourceType {
			run++
			if run > 3 {
				t.Fatalf("出现连续 %d 条同来源：%v", run, titlesOf(page1.Items))
			}
		} else {
			run = 1
		}
	}

	// 验证第 2 页稳定游标（limit=3 先拿首页，再用 next 拿第 2 页）
	p1, err := svc.ListRecommend(ctx, 0, Query{}, "", 3)
	if err != nil {
		t.Fatalf("首页失败：%v", err)
	}
	if !p1.HasMore || p1.Next.Zero() {
		t.Fatalf("应有下一页与有效 HotCursor：%+v", p1)
	}
	p2, err := svc.ListRecommend(ctx, 0, Query{}, EncodeHotCursor(p1.Next), 10)
	if err != nil {
		t.Fatalf("第 2 页失败：%v", err)
	}
	if len(p2.Items) == 0 {
		t.Fatal("第 2 页不应为空")
	}
	// 第 2 页不应包含 p1 最后一条
	lastID := p1.Items[len(p1.Items)-1].ID
	for _, it := range p2.Items {
		if it.ID == lastID {
			t.Fatalf("第 2 页重复返回了上一页游标条目 ID=%d", lastID)
		}
	}
}

func titlesOf(items []*Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Title
	}
	return out
}

type fakeClickDedup struct {
	seen    map[string]time.Duration
	lastKey string
	lastTTL time.Duration
}

func (f *fakeClickDedup) AllowClick(_ context.Context, key string, ttl time.Duration) bool {
	if f.seen == nil {
		f.seen = make(map[string]time.Duration)
	}
	f.lastKey = key
	f.lastTTL = ttl
	if _, dup := f.seen[key]; dup {
		return false
	}
	f.seen[key] = ttl
	return true
}

// TestRecordClickCountDedupAndHook 验证 RecordClick：
// 更新 click_count 与 hot_score + 10 分钟防刷 + 触发 postClickHook（带 panic 兜底）。
func TestRecordClickCountDedupAndHook(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	affRepo := NewMemoryAffinityRepo().WithClock(func() time.Time { return base })
	dedup := &fakeClickDedup{}

	var hookCalls [][2]int64
	svc := New(repo).
		WithClock(func() time.Time { return base }).
		WithAffinity(AffinityOptions{Repo: affRepo}).
		WithClickDedup(dedup).
		WithPostClickHook(func(_ context.Context, postID, userID int64) {
			hookCalls = append(hookCalls, [2]int64{postID, userID})
		})

	ctx := context.Background()
	postItem, _ := FromPost(88, "好帖", "", "", "", base.Add(-time.Hour))
	if err := svc.Upsert(ctx, postItem); err != nil {
		t.Fatal(err)
	}
	beforeScore := postItem.HotScore

	// 第一次点击：应累加 click_count、抬高 hot_score、触发 hook
	if err := svc.RecordClick(ctx, 7, postItem.ID); err != nil {
		t.Fatalf("第一次点击失败：%v", err)
	}
	after1, _ := svc.Get(ctx, postItem.ID)
	if after1.ClickCount != 1 {
		t.Fatalf("click_count 应为 1，实际 %d", after1.ClickCount)
	}
	if after1.HotScore <= beforeScore {
		t.Fatalf("点击后 hot_score 应升高：before=%v after=%v", beforeScore, after1.HotScore)
	}
	if dedup.lastTTL != 10*time.Minute {
		t.Fatalf("防刷 TTL 应为 10m，实际 %v", dedup.lastTTL)
	}
	if len(hookCalls) != 1 || hookCalls[0] != [2]int64{88, 7} {
		t.Fatalf("postClickHook 调用不符：%v", hookCalls)
	}

	// 10 分钟内同用户再点同一条：防刷拦截，click_count 与 hook 不再增加
	if err := svc.RecordClick(ctx, 7, postItem.ID); err != nil {
		t.Fatalf("第二次点击失败：%v", err)
	}
	after2, _ := svc.Get(ctx, postItem.ID)
	if after2.ClickCount != 1 {
		t.Fatalf("防刷期间 click_count 应保持 1，实际 %d", after2.ClickCount)
	}
	if len(hookCalls) != 1 {
		t.Fatalf("防刷期间 hook 不应重复触发：%v", hookCalls)
	}

	// 非帖子来源不触发 postClickHook
	ann, _ := FromAnnouncement(99, "通知", "", false, base.Add(-time.Hour), nil)
	if err := svc.Upsert(ctx, ann); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordClick(ctx, 7, ann.ID); err != nil {
		t.Fatal(err)
	}
	if len(hookCalls) != 1 {
		t.Fatalf("公告点击不应触发 postClickHook：%v", hookCalls)
	}

	// postClickHook panic 必须被 recover 兜底
	svc.WithClickDedup(nil).WithPostClickHook(func(_ context.Context, _, _ int64) {
		panic("boom")
	})
	if err := svc.RecordClick(ctx, 8, postItem.ID); err != nil {
		t.Fatalf("hook panic 不应导致 RecordClick 报错：%v", err)
	}
}

// TestSyncMetricsAndRecomputeHotScores 验证互动同步与时间窗口批量重算。
func TestSyncMetricsAndRecomputeHotScores(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return now })
	svc := New(repo).WithClock(func() time.Time { return now })
	ctx := context.Background()

	// 不存在的源：幂等返回 nil
	if err := svc.SyncMetrics(ctx, SourcePost, 9999, content.Metrics{Likes: 5}); err != nil {
		t.Fatalf("不存在的源同步应幂等返回 nil，实际 %v", err)
	}

	recent, _ := FromPost(1, "近期帖子", "", "", "", now.Add(-2*time.Hour))
	old, _ := FromPost(2, "40天前帖子", "", "", "", now.Add(-40*24*time.Hour))
	if err := svc.Upsert(ctx, recent); err != nil {
		t.Fatal(err)
	}
	if err := svc.Upsert(ctx, old); err != nil {
		t.Fatal(err)
	}

	m := content.Metrics{Clicks: 10, Likes: 4, Replies: 2, Favorites: 3}
	if err := svc.SyncMetrics(ctx, SourcePost, 1, m); err != nil {
		t.Fatalf("SyncMetrics 失败：%v", err)
	}
	got, _ := svc.Get(ctx, recent.ID)
	wantScore := content.HotScore(m, 2*time.Hour, SourcePrior(SourcePost))
	if got.ClickCount != 10 || got.LikeCount != 4 || got.ReplyCount != 2 || got.FavoriteCount != 3 {
		t.Fatalf("计数未更新：%+v", got)
	}
	if math.Abs(got.HotScore-wantScore) > 1e-12 {
		t.Fatalf("hot_score 不符：got=%v want=%v", got.HotScore, wantScore)
	}

	// 时钟推进 24 小时，仅重算最近 30 天内条目
	later := now.Add(24 * time.Hour)
	repo.WithClock(func() time.Time { return later })
	svc.WithClock(func() time.Time { return later })
	oldScoreBefore := old.HotScore

	updated, err := svc.RecomputeHotScores(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("RecomputeHotScores 失败：%v", err)
	}
	if updated != 1 {
		t.Fatalf("30 天窗口内应只更新 1 条，实际 %d", updated)
	}
	gotRecent, _ := svc.Get(ctx, recent.ID)
	gotOld, _ := svc.Get(ctx, old.ID)
	if gotRecent.HotScore >= wantScore {
		t.Fatalf("推进 24 小时后近期条目热度应衰减：before=%v after=%v", wantScore, gotRecent.HotScore)
	}
	if gotOld.HotScore != oldScoreBefore {
		t.Fatalf("窗口外旧条目不应被重算：before=%v after=%v", oldScoreBefore, gotOld.HotScore)
	}

	// IncrementClick 对不存在 id 返回 ErrNotFound
	if _, err := repo.IncrementClick(ctx, 99999, later); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的 id 应返回 ErrNotFound，实际 %v", err)
	}
}

// TestHTTPSortModesAndItemViewFields 验证 GET /feed 的 sort 参数、q 自动切 latest、itemView 字段与不透出 hotScore。
func TestHTTPSortModesAndItemViewFields(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	svc := New(repo).WithClock(func() time.Time { return base })
	ctx := context.Background()

	// 旧但超热
	oldHot, _ := FromPost(1, "旧热篮球", "", "", "", base.Add(-10*time.Hour))
	if err := svc.Upsert(ctx, oldHot); err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncMetrics(ctx, SourcePost, 1, content.Metrics{Clicks: 30, Likes: 10, Replies: 5, Favorites: 8}); err != nil {
		t.Fatal(err)
	}
	// 新但零互动
	newLow, _ := FromPost(2, "新冷篮球", "", "", "", base.Add(-1*time.Minute))
	if err := svc.Upsert(ctx, newLow); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(school.CtxUserID, "101")
		c.Next()
	})
	Register(r, svc)

	// 1. 未知 sort 返回 400
	if code, _ := getJSON(t, r, "/feed?sort=invalid"); code != http.StatusBadRequest {
		t.Fatalf("未知 sort 应返回 400，实际 %d", code)
	}

	// 2. 默认 sort=recommend：旧热排第一，且响应含四维计数但不含 hotScore
	code, body := getJSON(t, r, "/feed")
	if code != http.StatusOK {
		t.Fatalf("默认请求应 200，实际 %d（%s）", code, body)
	}
	if strings.Contains(string(body), "hotScore") {
		t.Fatalf("响应不应透出 hotScore：%s", body)
	}
	var recResp listResponse
	if err := json.Unmarshal(body, &recResp); err != nil {
		t.Fatal(err)
	}
	if len(recResp.Items) != 2 || recResp.Items[0].Title != "旧热篮球" {
		t.Fatalf("默认 recommend 应让旧热排第一，实际 %+v", recResp.Items)
	}
	if recResp.Items[0].ClickCount != 30 || recResp.Items[0].LikeCount != 10 ||
		recResp.Items[0].ReplyCount != 5 || recResp.Items[0].FavoriteCount != 8 {
		t.Fatalf("四维计数透出不符：%+v", recResp.Items[0])
	}

	// 3. sort=hot：同样旧热排第一
	code, body = getJSON(t, r, "/feed?sort=hot")
	if code != http.StatusOK {
		t.Fatalf("sort=hot 应 200，实际 %d", code)
	}
	var hotResp listResponse
	_ = json.Unmarshal(body, &hotResp)
	if hotResp.Items[0].Title != "旧热篮球" {
		t.Fatalf("sort=hot 应让旧热排第一，实际 %+v", hotResp.Items)
	}

	// 4. sort=latest：新冷排第一
	code, body = getJSON(t, r, "/feed?sort=latest")
	if code != http.StatusOK {
		t.Fatalf("sort=latest 应 200，实际 %d", code)
	}
	var latestResp listResponse
	_ = json.Unmarshal(body, &latestResp)
	if latestResp.Items[0].Title != "新冷篮球" {
		t.Fatalf("sort=latest 应让新冷排第一，实际 %+v", latestResp.Items)
	}

	// 5. 带搜索词 q 且未指定 sort：自动走 latest（新冷排第一）
	code, body = getJSON(t, r, "/feed?q="+url.QueryEscape("篮球"))
	if code != http.StatusOK {
		t.Fatalf("搜索应 200，实际 %d", code)
	}
	var searchResp listResponse
	_ = json.Unmarshal(body, &searchResp)
	if len(searchResp.Items) != 2 || searchResp.Items[0].Title != "新冷篮球" {
		t.Fatalf("带 q 未指定 sort 时应自动走 latest，实际 %+v", searchResp.Items)
	}
}
