package feed

// 内容流的核心行为测试。
//
// 重点覆盖四类最容易错的地方：
//   1. 排序三元组（pinned DESC, feed_at DESC, id DESC）与游标的一致性；
//   2. 筛选白名单（未知 source 必须报错，不能静默退化成不过滤）；
//   3. 搜索（中文子串、通配符转义）；
//   4. 源分档（未实现的 activity/ad 不许写入）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func newTestService() (*Service, *MemoryRepo) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	svc := New(repo).WithClock(func() time.Time { return base })
	return svc, repo
}

// ── 源白名单 ────────────────────────────────────────────────

// TestParseSourceStrict 验证不宽容匹配。
func TestParseSourceStrict(t *testing.T) {
	if _, ok := ParseSource("post"); !ok {
		t.Fatal("合法来源应解析成功")
	}
	if _, ok := ParseSource("POST"); ok {
		t.Fatal("大小写不符不应匹配（宽容匹配会让拼错的筛选静默失效）")
	}
	if _, ok := ParseSource("unknown"); ok {
		t.Fatal("未知来源不应匹配")
	}
	if _, ok := ParseSource(""); ok {
		t.Fatal("空串不应匹配")
	}
}

// TestAllSourcesMatchSpecs 锁住「闭集三处一致」：
// SourceType 常量、sourceSpecs、migration 的 CHECK 约束。
//
// 这里只能校验前两者（migration 是 SQL），但少一个源、
// 或新增源忘了加 spec，都会被这条测试发现。
func TestAllSourcesMatchSpecs(t *testing.T) {
	all := AllSources()
	if len(all) != len(sourceSpecs) {
		t.Fatalf("AllSources 有 %d 个，sourceSpecs 有 %d 个，必须一致",
			len(all), len(sourceSpecs))
	}
	for _, st := range all {
		if _, ok := sourceSpecs[st]; !ok {
			t.Fatalf("来源 %q 在 AllSources 里但不在 sourceSpecs 里", st)
		}
	}
	// 反向：specs 里不能有 AllSources 之外的
	for st := range sourceSpecs {
		found := false
		for _, s := range all {
			if s == st {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("来源 %q 在 sourceSpecs 里但不在 AllSources 里", st)
		}
	}
}

// TestUnimplementedSourcesRejectWrites 验证未实现的来源（当前为 ad）不能写入。
func TestUnimplementedSourcesRejectWrites(t *testing.T) {
	for _, st := range []SourceType{SourceAd} {
		if st.IsImplemented() {
			t.Fatalf("%q 现在不该标记为已实现", st)
		}
		_, err := BuildItem(SourceInput{
			SourceType:  st,
			SourceID:    1,
			Title:       "测试",
			PublishedAt: time.Now(),
		})
		if err == nil {
			t.Fatalf("%q 未实现，写入必须报错", st)
		}
		if !errors.Is(err, ErrInvalidSource) {
			t.Fatalf("%q 应返回 ErrInvalidSource，实际 %v", st, err)
		}
	}
}

// ── 排序与游标 ──────────────────────────────────────────────

// TestListSortsByTriple 验证三元组排序。
func TestListSortsByTriple(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 造三条：普通(较新)、普通(较旧)、置顶(最旧)
	mk := func(id int64, title string, at time.Time, pinned bool) {
		it, err := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: id, Title: title,
			PublishedAt: at, Pinned: pinned,
		})
		if err != nil {
			t.Fatalf("构造失败：%v", err)
		}
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	mk(1, "普通较新", base.Add(-1*time.Hour), false)
	mk(2, "普通较旧", base.Add(-5*time.Hour), false)
	mk(3, "置顶最旧", base.Add(-48*time.Hour), true)

	page, err := svc.List(ctx, Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(page.Items))
	}
	// 置顶必须第一，即使它最旧
	if page.Items[0].Title != "置顶最旧" {
		t.Fatalf("置顶应排第一，实际 %q", page.Items[0].Title)
	}
	if page.Items[1].Title != "普通较新" {
		t.Fatalf("第二应是较新的普通内容，实际 %q", page.Items[1].Title)
	}
	if page.Items[2].Title != "普通较旧" {
		t.Fatalf("第三应是最旧的普通内容，实际 %q", page.Items[2].Title)
	}
}

// TestCursorPaginationNoDuplicates 是游标翻页最容易错的点：
// 翻页过程中不能重复也不能漏条。
func TestCursorPaginationNoDuplicates(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 20 条，时间各不相同
	for i := 0; i < 20; i++ {
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1),
			Title:       "内容" + string(rune('A'+i)),
			PublishedAt: base.Add(-time.Duration(i) * time.Minute),
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	seen := map[int64]bool{}
	cursor := ""
	pages := 0
	for {
		page, err := svc.List(ctx, Query{}, cursor, 6)
		if err != nil {
			t.Fatalf("List 失败：%v", err)
		}
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Fatalf("内容 ID=%d 在翻页中重复出现", it.ID)
			}
			seen[it.ID] = true
		}
		pages++
		if !page.HasMore {
			break
		}
		cursor = EncodeCursor(page.Next)
		if pages > 10 {
			t.Fatal("翻页次数异常，可能死循环")
		}
	}
	if len(seen) != 20 {
		t.Fatalf("应遍历到 20 条，实际 %d 条（有漏条）", len(seen))
	}
}

// TestCursorSameTimestamp 验证同一时刻的多条不会在翻页时被整批跳过。
//
// 这是 pagination 包注释里记着的真实 bug：用毫秒精度编码会让同毫秒的行
// 在翻页时一起跳过。三元组里的 id 就是为此兜底的。
func TestCursorSameTimestamp(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 5 条完全相同的 feed_at
	for i := 0; i < 5; i++ {
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1),
			Title: "同时刻" + string(rune('A'+i)), PublishedAt: at,
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	seen := map[int64]bool{}
	cursor := ""
	for {
		page, err := svc.List(ctx, Query{}, cursor, 2)
		if err != nil {
			t.Fatalf("List 失败：%v", err)
		}
		for _, it := range page.Items {
			seen[it.ID] = true
		}
		if !page.HasMore {
			break
		}
		cursor = EncodeCursor(page.Next)
	}
	if len(seen) != 5 {
		t.Fatalf("同一时刻的 5 条应全部翻到，实际 %d 条", len(seen))
	}
}

// TestInvalidCursorRejected 验证非法游标报错而不是当第一页。
func TestInvalidCursorRejected(t *testing.T) {
	svc, _ := newTestService()
	_, err := svc.List(context.Background(), Query{}, "这不是合法游标", 10)
	if err == nil {
		t.Fatal("非法游标必须报错")
	}
	if !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("应返回 ErrInvalidCursor，实际 %v", err)
	}
}

// ── 筛选 ────────────────────────────────────────────────────

// TestFilterBySource 验证按来源筛选。
func TestFilterBySource(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	p, _ := FromPost(1, "帖子", "正文", "", "作者", base)
	_ = svc.Upsert(ctx, p)
	a, _ := FromAnnouncement(1, "通知", "正文", false, base, nil)
	_ = svc.Upsert(ctx, a)

	page, err := svc.List(ctx, Query{Source: SourcePost}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 1 || page.Items[0].SourceType != SourcePost {
		t.Fatalf("应只剩帖子，实际 %+v", page.Items)
	}
}

// TestFilterUnknownSourceRejected 验证未知来源报错。
//
// 关键：不能静默退化成「不过滤」——用户以为筛了，实际拿到全部内容。
func TestFilterUnknownSourceRejected(t *testing.T) {
	svc, _ := newTestService()
	_, err := svc.List(context.Background(), Query{Source: "not_a_source"}, "", 10)
	if err == nil {
		t.Fatal("未知来源必须报错")
	}
	if !errors.Is(err, ErrInvalidSource) {
		t.Fatalf("应返回 ErrInvalidSource，实际 %v", err)
	}
}

// TestFilterByPinned 验证置顶三态。
func TestFilterByPinned(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	a, _ := FromAnnouncement(1, "置顶通知", "", true, base, nil)
	_ = svc.Upsert(ctx, a)
	b, _ := FromAnnouncement(2, "普通通知", "", false, base, nil)
	_ = svc.Upsert(ctx, b)

	yes := true
	page, _ := svc.List(ctx, Query{Pinned: &yes}, "", 10)
	if len(page.Items) != 1 || page.Items[0].Title != "置顶通知" {
		t.Fatalf("只筛置顶应得 1 条，实际 %d 条", len(page.Items))
	}

	no := false
	page, _ = svc.List(ctx, Query{Pinned: &no}, "", 10)
	if len(page.Items) != 1 || page.Items[0].Title != "普通通知" {
		t.Fatalf("只筛非置顶应得 1 条，实际 %d 条", len(page.Items))
	}

	// nil 不筛
	page, _ = svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 2 {
		t.Fatalf("不筛应得 2 条，实际 %d", len(page.Items))
	}
}

// TestFilterByTimeRange 验证时间范围。
func TestFilterByTimeRange(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 5; i++ {
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1), Title: "t",
			PublishedAt: base.Add(-time.Duration(i) * 24 * time.Hour),
		})
		_ = svc.Upsert(ctx, it)
	}

	page, _ := svc.List(ctx, Query{
		From: base.Add(-2 * time.Hour),
	}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("只应剩最近 2 小时内的 1 条，实际 %d", len(page.Items))
	}
}

// ── 搜索 ────────────────────────────────────────────────────

// TestSearchMatchesTitleAndBody 验证标题与正文都能搜到。
func TestSearchMatchesTitleAndBody(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	a, _ := FromPost(1, "周末篮球赛报名", "正文无关", "", "作者", base)
	_ = svc.Upsert(ctx, a)
	b, _ := FromPost(2, "摄影比赛", "评选方式篮球相关", "", "作者", base)
	_ = svc.Upsert(ctx, b)
	c, _ := FromPost(3, "讲座通知", "量子计算", "", "作者", base)
	_ = svc.Upsert(ctx, c)

	page, err := svc.List(ctx, Query{Keyword: "篮球"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("「篮球」应命中 2 条（标题 1 + 正文 1），实际 %d", len(page.Items))
	}
}

// TestSearchCaseInsensitive 验证大小写不敏感。
func TestSearchCaseInsensitive(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	a, _ := FromPost(1, "Python 入门", "", "", "作者", base)
	_ = svc.Upsert(ctx, a)

	for _, kw := range []string{"python", "PYTHON", "Python"} {
		page, _ := svc.List(ctx, Query{Keyword: kw}, "", 10)
		if len(page.Items) != 1 {
			t.Fatalf("关键词 %q 应命中 1 条，实际 %d", kw, len(page.Items))
		}
	}
}

// TestSearchEmptyReturnsAll 验证空关键词等于不搜。
func TestSearchEmptyReturnsAll(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	a, _ := FromPost(1, "a", "", "", "", base)
	_ = svc.Upsert(ctx, a)
	b, _ := FromPost(2, "b", "", "", "", base)
	_ = svc.Upsert(ctx, b)

	page, _ := svc.List(ctx, Query{Keyword: "   "}, "", 10)
	if len(page.Items) != 2 {
		t.Fatalf("空白关键词应视为不搜，实际 %d 条", len(page.Items))
	}
}

// TestSearchCombinedWithFilter 验证搜索与筛选叠加。
func TestSearchCombinedWithFilter(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	p, _ := FromPost(1, "篮球赛", "", "", "", base)
	_ = svc.Upsert(ctx, p)
	a, _ := FromAnnouncement(1, "篮球场地通知", "", false, base, nil)
	_ = svc.Upsert(ctx, a)

	page, _ := svc.List(ctx, Query{Source: SourceAnnouncement, Keyword: "篮球"}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("应只剩通知类的篮球内容，实际 %d 条", len(page.Items))
	}
	if page.Items[0].SourceType != SourceAnnouncement {
		t.Fatalf("来源应被筛选，实际 %q", page.Items[0].SourceType)
	}
}

// ── 幂等与过期 ──────────────────────────────────────────────

// TestUpsertIdempotent 验证同源重复写入不产生重复条目。
func TestUpsertIdempotent(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 3; i++ {
		it, _ := FromPost(42, "同一篇", "正文", "", "作者", base)
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("第 %d 次写入失败：%v", i+1, err)
		}
	}
	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("同源重复写入应只有 1 条，实际 %d", len(page.Items))
	}
}

// TestExpiredItemsHidden 验证过期内容不出现在列表里。
func TestExpiredItemsHidden(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	svc := New(repo).WithClock(func() time.Time { return base })
	ctx := context.Background()

	past := base.Add(-time.Hour)
	it, _ := BuildItem(SourceInput{
		SourceType: SourceAnnouncement, SourceID: 1, Title: "已过期",
		PublishedAt: base.Add(-2 * time.Hour), ExpiresAt: &past,
	})
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 0 {
		t.Fatalf("过期内容不该出现，实际 %d 条", len(page.Items))
	}
}

// ── 校验 ────────────────────────────────────────────────────

func TestValidateRejectsEmptyTitle(t *testing.T) {
	it := &Item{SourceType: SourcePost, SourceID: 1, FeedAt: time.Now()}
	if err := it.Validate(); err == nil {
		t.Fatal("空标题必须报错")
	}
}

func TestValidateRejectsZeroFeedAt(t *testing.T) {
	it := &Item{SourceType: SourcePost, SourceID: 1, Title: "t"}
	if err := it.Validate(); err == nil {
		t.Fatal("零值 feed_at 必须报错")
	}
}

func TestValidateRejectsUnknownSource(t *testing.T) {
	it := &Item{SourceType: "bogus", SourceID: 1, Title: "t", FeedAt: time.Now()}
	if err := it.Validate(); err == nil {
		t.Fatal("未知来源必须报错")
	}
}

// TestValidateTruncatesLongSummary 验证超长摘要被截断而非拒绝。
func TestValidateTruncatesLongSummary(t *testing.T) {
	it := &Item{
		SourceType: SourcePost, SourceID: 1, Title: "t",
		Summary: strings.Repeat("字", 500), FeedAt: time.Now(),
	}
	if err := it.Validate(); err != nil {
		t.Fatalf("超长摘要不该导致失败：%v", err)
	}
	if len([]rune(it.Summary)) > 300 {
		t.Fatalf("摘要应被截断到 300 字，实际 %d", len([]rune(it.Summary)))
	}
}

// ── 各源构造器 ──────────────────────────────────────────────

// TestFromActivityUsesStartAt 验证活动的 feed_at 用开始时间而非发布时间。
//
// 这是「为什么需要 feed_at 而不复用 published_at」的核心用例：
// 下月才办的活动，按发布时间排会被埋在昨天的帖子下面。
func TestFromActivityUsesStartAt(t *testing.T) {
	start := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	it, err := FromActivity(1, "下月活动", "摘要", "/activities/1/cover", start, "体育馆", nil)
	if err != nil {
		t.Fatalf("FromActivity 失败：%v", err)
	}
	if !it.FeedAt.Equal(start) {
		t.Fatalf("活动 feed_at 应使用 startAt，期望 %v，实际 %v", start, it.FeedAt)
	}
	if it.SourceType != SourceActivity || it.SourceID != 1 {
		t.Fatalf("来源不符：%+v", it)
	}
}

// TestFromPostSummaryTruncated 验证帖子摘要来自正文前 120 字。
func TestFromPostSummaryTruncated(t *testing.T) {
	body := strings.Repeat("正文", 200)
	it, err := FromPost(1, "标题", body, "", "作者", time.Now())
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if len([]rune(it.Summary)) > 121 { // 120 + 省略号
		t.Fatalf("摘要应截断到约 120 字，实际 %d", len([]rune(it.Summary)))
	}
	if it.Title != "标题" {
		t.Fatalf("标题应保留，实际 %q", it.Title)
	}
}

// TestFromAnnouncementCarriesPinnedAndExpiry 验证通知带置顶与过期。
func TestFromAnnouncementCarriesPinnedAndExpiry(t *testing.T) {
	exp := time.Now().Add(24 * time.Hour)
	it, err := FromAnnouncement(1, "通知", "正文", true, time.Now(), &exp)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if !it.Pinned {
		t.Fatal("置顶应被保留")
	}
	if it.ExpiresAt == nil || !it.ExpiresAt.Equal(exp) {
		t.Fatal("过期时间应被保留")
	}
}

// ── 分页参数 ────────────────────────────────────────────────

// TestLimitClamped 验证超上限被截断而不是报错。
func TestLimitClamped(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 150; i++ {
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1), Title: "t",
			PublishedAt: base.Add(-time.Duration(i) * time.Minute),
		})
		_ = svc.Upsert(ctx, it)
	}

	page, err := svc.List(ctx, Query{}, "", 999)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) > MaxLimit {
		t.Fatalf("limit 应被截断到 %d，实际返回 %d 条", MaxLimit, len(page.Items))
	}
}

// TestDefaultLimit 验证 limit<=0 时用默认值。
func TestDefaultLimit(t *testing.T) {
	svc, _ := newTestService()
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 30; i++ {
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1), Title: "t",
			PublishedAt: base.Add(-time.Duration(i) * time.Minute),
		})
		_ = svc.Upsert(ctx, it)
	}

	page, _ := svc.List(ctx, Query{}, "", 0)
	if len(page.Items) != DefaultLimit {
		t.Fatalf("默认应返回 %d 条，实际 %d", DefaultLimit, len(page.Items))
	}
}
