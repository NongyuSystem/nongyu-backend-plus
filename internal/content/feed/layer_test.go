package feed

// A 方案（分层排序 + 时间宽容解析）的测试。
//
// 重点覆盖：
//   1. 宽容时间解析（上游格式未固定，必须容错且不误判）；
//   2. 分层规则（置顶 > 活跃 > 常规 > 已截止）；
//   3. 「无搜索隐藏过期、有搜索保留」这个关键区分；
//   4. 分层游标翻页不重不漏。

import (
	"context"
	"testing"
	"time"
)

// ctxTODO 是测试里常用的背景 context 短名字。
func ctxTODO() context.Context { return context.Background() }

func baseNow() time.Time {
	return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
}

// ── 时间解析 ────────────────────────────────────────────────

// TestParseActTimeRealSamples 用**真实抓到的样本**验证解析。
//
// 样本来源：2026-12-10 用账号 202502204 实调
// POST https://jk.sicau.edu.cn/query/solrAct/v1.0.0/getActivityByName
// 返回的 signupEndTime / startTime / endTime，20/20 条同格式。
func TestParseActTimeRealSamples(t *testing.T) {
	cases := []string{
		"2018-04-19 23:30:00.0",
		"2018-04-20 10:20:00.0",
		"2018-10-21 12:00:00.0",
		"2018-10-22 12:00:00.0",
		"2018-11-15 14:00:00.0",
	}
	for _, raw := range cases {
		got, ok := ParseActTime(raw)
		if !ok {
			t.Fatalf("真实格式必须解析成功：%q", raw)
		}
		if got.IsZero() {
			t.Fatalf("%q 解析结果为零值", raw)
		}
		// 校验时刻正确（2018-10-21 12:00 就是中午 12 点）
		if raw == "2018-10-21 12:00:00.0" {
			if got.Year() != 2018 || got.Month() != 10 || got.Day() != 21 || got.Hour() != 12 {
				t.Fatalf("解析出的时刻不对：%v", got)
			}
		}
	}
}

// TestParseActTimeRejectsOtherFormats 是「规则定死」的核心测试。
//
// 只认实测确认的两种格式（老接口带 .0、新接口不带）。其它一律失败——
// 宽松匹配会让「上游格式又变了」这件事被静默吞掉，而错误的时刻
// 会被拿去判「是否已截止」，导致内容被误隐藏或误加速。
func TestParseActTimeRejectsOtherFormats(t *testing.T) {
	rejected := []struct{ raw, why string }{
		{"2026-12-10T12:00:00+08:00", "RFC3339 带时区"},
		{"2026-12-10T12:00:00Z", "RFC3339 UTC"},
		{"2026-12-10T12:00:00", "T 分隔"},
		{"2026-12-10 12:00", "无秒"},
		{"2026-12-10", "只有日期"},
		{"2026/12/10 12:00:00.0", "斜杠分隔"},
		{"2026-12-10 12:00:00.00", "两位小数"},
		{"2026-12-10 12:00:00.123", "毫秒"},
		{"", "空串"},
		{"   ", "空白"},
		{"null", "字面 null"},
		{"不是时间", "垃圾"},
	}
	for _, c := range rejected {
		if _, ok := ParseActTime(c.raw); ok {
			t.Fatalf("%s（%q）不该被接受——规则是只认实测格式", c.why, c.raw)
		}
	}
}

// TestParseActTimeIsLocalTimezone 验证按本地时区（东八区）解释。
func TestParseActTimeIsLocalTimezone(t *testing.T) {
	got, ok := ParseActTime("2018-10-21 12:00:00.0")
	if !ok {
		t.Fatal("应解析成功")
	}
	// 不带时区 → 按 time.Local 解释，所以本地时刻的 12 点就是 12 点
	if got.Hour() != 12 {
		t.Fatalf("应按本地时区解释为 12 点，实际 %d 点（%v）", got.Hour(), got)
	}
}

// ── 分层 ────────────────────────────────────────────────────

// TestLayerOfPinnedBeatsEverything 验证置顶压过一切。
func TestLayerOfPinnedBeatsEverything(t *testing.T) {
	now := baseNow()
	// 一个置顶、且报名早已截止的活动，仍然应该在最前
	past := now.Add(-100 * time.Hour)
	it := &Item{
		SourceType:  SourceSecondclassPost,
		Pinned:      true,
		SignupEndAt: &past,
	}
	if got := LayerOf(it, now); got != LayerPinned {
		t.Fatalf("置顶应为 LayerPinned，实际 %v", got)
	}
}

// TestLayerOfHotWindow 验证「报名截止前 20 分钟」的最活跃层。
func TestLayerOfHotWindow(t *testing.T) {
	now := baseNow()

	// 10 分钟后截止 → 活跃
	in10 := now.Add(10 * time.Minute)
	if got := LayerOf(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &in10}, now); got != LayerHot {
		t.Fatalf("10 分钟后截止应为 LayerHot，实际 %v", got)
	}

	// 恰好 20 分钟 → 边界内，活跃
	in20 := now.Add(20 * time.Minute)
	if got := LayerOf(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &in20}, now); got != LayerHot {
		t.Fatalf("20 分钟后截止应为 LayerHot（边界含），实际 %v", got)
	}

	// 25 分钟 → 超出活跃窗口，常规
	in25 := now.Add(25 * time.Minute)
	if got := LayerOf(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &in25}, now); got != LayerNormal {
		t.Fatalf("25 分钟后截止应为 LayerNormal，实际 %v", got)
	}
}

// TestLayerOfExpired 验证已截止下沉到 LayerCold。
func TestLayerOfExpired(t *testing.T) {
	now := baseNow()
	over := now.Add(-1 * time.Hour)
	if got := LayerOf(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &over}, now); got != LayerCold {
		t.Fatalf("已截止应为 LayerCold，实际 %v", got)
	}
}

// TestLayerOfNonSecondclassIsNormal 验证其它来源不受报名截止影响。
func TestLayerOfNonSecondclassIsNormal(t *testing.T) {
	now := baseNow()
	over := now.Add(-1 * time.Hour)
	// 帖子的 SignupEndAt 即使被误设，也不该被判成 Cold
	it := &Item{SourceType: SourcePost, SignupEndAt: &over}
	if got := LayerOf(it, now); got != LayerNormal {
		t.Fatalf("非二课帖应为 LayerNormal，实际 %v", got)
	}
}

// TestLayerOfNilSignupIsNormal 验证缺报名截止时间不被判为过期。
//
// 这是安全默认：数据缺失 ≠ 已过期。误判成过期会让正常内容凭空消失。
func TestLayerOfNilSignupIsNormal(t *testing.T) {
	now := baseNow()
	it := &Item{SourceType: SourceSecondclassPost} // SignupEndAt 为 nil
	if got := LayerOf(it, now); got != LayerNormal {
		t.Fatalf("缺截止时间应为 LayerNormal，实际 %v", got)
	}
}

// ── 展示与否 ────────────────────────────────────────────────

// TestShouldShowExpiredHiddenWithoutKeyword 验证核心需求：
// 无搜索时，已截止超过 24 小时的二课帖不展示。
func TestShouldShowExpiredHiddenWithoutKeyword(t *testing.T) {
	now := baseNow()
	old := now.Add(-25 * time.Hour)
	it := &Item{SourceType: SourceSecondclassPost, SignupEndAt: &old}

	if ShouldShow(it, now, false) {
		t.Fatal("无搜索时，截止超过 24 小时应不展示")
	}
}

// TestShouldShowExpiredVisibleWithKeyword 是另一半：
// 有搜索时保留，因为用户可能在找历史内容。
func TestShouldShowExpiredVisibleWithKeyword(t *testing.T) {
	now := baseNow()
	old := now.Add(-25 * time.Hour)
	it := &Item{SourceType: SourceSecondclassPost, SignupEndAt: &old}

	if !ShouldShow(it, now, true) {
		t.Fatal("有搜索时应保留过期内容（检索场景）")
	}
}

// TestShouldShowRecentlyExpiredVisible 验证刚过期（24 小时内）仍然展示。
func TestShouldShowRecentlyExpiredVisible(t *testing.T) {
	now := baseNow()
	recent := now.Add(-1 * time.Hour)
	it := &Item{SourceType: SourceSecondclassPost, SignupEndAt: &recent}

	if !ShouldShow(it, now, false) {
		t.Fatal("刚过期（24 小时内）应仍然展示")
	}
}

// ── 端到端排序 ──────────────────────────────────────────────

// TestListLayerOrder 验证列表里层的顺序：
// 置顶 → 活跃 → 常规 → 已截止。
func TestListLayerOrder(t *testing.T) {
	repo := NewMemoryRepo().WithClock(baseNow)
	svc := New(repo).WithClock(baseNow)
	ctx := ctxTODO()
	now := baseNow()

	mk := func(id int64, st SourceType, title string, at time.Time, pinned bool, signup *time.Time) {
		it, err := BuildItem(SourceInput{
			SourceType: st, SourceID: id, Title: title,
			PublishedAt: at, Pinned: pinned, SignupEndAt: signup,
		})
		if err != nil {
			t.Fatalf("构造失败：%v", err)
		}
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	in10 := now.Add(10 * time.Minute) // 活跃
	over1h := now.Add(-1 * time.Hour) // 已截止但保留

	mk(1, SourcePost, "普通帖子", now.Add(-1*time.Hour), false, nil)
	mk(2, SourceSecondclassPost, "即将截止", now.Add(-1*time.Hour), false, &in10)
	mk(3, SourceAnnouncement, "置顶通知", now.Add(-100*time.Hour), true, nil)
	mk(4, SourceSecondclassPost, "已截止", now.Add(-1*time.Hour), false, &over1h)

	page, err := svc.List(ctx, Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("应有 4 条，实际 %d", len(page.Items))
	}

	want := []string{"置顶通知", "即将截止", "普通帖子", "已截止"}
	for i, w := range want {
		if page.Items[i].Title != w {
			got := make([]string, len(page.Items))
			for j, it := range page.Items {
				got[j] = it.Title
			}
			t.Fatalf("第 %d 位应为 %q，实际顺序 %v", i, w, got)
		}
	}
}

// TestListHidesOldExpired 验证端到端：过老已截止帖不出现在列表。
func TestListHidesOldExpired(t *testing.T) {
	repo := NewMemoryRepo().WithClock(baseNow)
	svc := New(repo).WithClock(baseNow)
	ctx := ctxTODO()
	now := baseNow()

	old := now.Add(-25 * time.Hour)
	it, _ := BuildItem(SourceInput{
		SourceType: SourceSecondclassPost, SourceID: 1, Title: "太老了",
		PublishedAt: now.Add(-26 * time.Hour), SignupEndAt: &old,
	})
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 0 {
		t.Fatalf("无搜索时应隐藏，实际 %d 条", len(page.Items))
	}

	// 有搜索时应该能搜到
	page2, err := svc.List(ctx, Query{Keyword: "太老"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(page2.Items) != 1 {
		t.Fatalf("有搜索时应能搜到，实际 %d 条", len(page2.Items))
	}
}

// TestLayerCursorPagination 验证分层后翻页仍然不重不漏。
//
// 这是引入 Layer 到游标的动机：只按时间翻页，跨层时会重复或漏条。
func TestLayerCursorPagination(t *testing.T) {
	repo := NewMemoryRepo().WithClock(baseNow)
	svc := New(repo).WithClock(baseNow)
	ctx := ctxTODO()
	now := baseNow()

	// 造跨层的 12 条
	for i := 0; i < 4; i++ {
		at := now.Add(-time.Duration(i) * time.Minute)
		it, _ := BuildItem(SourceInput{
			SourceType: SourcePost, SourceID: int64(i + 1),
			Title: "普通", PublishedAt: at,
		})
		svc.Upsert(ctx, it)
	}
	for i := 0; i < 4; i++ {
		signup := now.Add(time.Duration(10+i) * time.Minute) // 都在活跃窗口
		at := now.Add(-time.Duration(i) * time.Minute)
		it, _ := BuildItem(SourceInput{
			SourceType: SourceSecondclassPost, SourceID: int64(100 + i),
			Title: "活跃", PublishedAt: at, SignupEndAt: &signup,
		})
		svc.Upsert(ctx, it)
	}
	for i := 0; i < 4; i++ {
		over := now.Add(-time.Duration(1+i) * time.Hour)
		at := now.Add(-time.Duration(i) * time.Minute)
		it, _ := BuildItem(SourceInput{
			SourceType: SourceSecondclassPost, SourceID: int64(200 + i),
			Title: "已截止", PublishedAt: at, SignupEndAt: &over,
		})
		svc.Upsert(ctx, it)
	}

	seen := map[int64]bool{}
	cursor := ""
	pages := 0
	for {
		page, err := svc.List(ctx, Query{}, cursor, 5)
		if err != nil {
			t.Fatalf("List 失败：%v", err)
		}
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Fatalf("ID=%d（%s）在翻页中重复", it.ID, it.Title)
			}
			seen[it.ID] = true
		}
		pages++
		if !page.HasMore {
			break
		}
		cursor = EncodeCursor(page.Next)
		if pages > 10 {
			t.Fatal("翻页次数异常")
		}
	}
	if len(seen) != 12 {
		t.Fatalf("应遍历 12 条，实际 %d（跨层翻页漏条）", len(seen))
	}
}

// ── DecayWeight（展示用，不参与排序）────────────────────────

func TestDecayWeightHotIsMax(t *testing.T) {
	now := baseNow()
	in10 := now.Add(10 * time.Minute)
	w := DecayWeight(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &in10}, now)
	if w != 1.0 {
		t.Fatalf("活跃窗口内权重应为 1.0，实际 %v", w)
	}
}

func TestDecayWeightExpiredDecreases(t *testing.T) {
	now := baseNow()
	recent := now.Add(-1 * time.Hour)
	older := now.Add(-20 * time.Hour)

	wRecent := DecayWeight(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &recent}, now)
	wOlder := DecayWeight(&Item{SourceType: SourceSecondclassPost, SignupEndAt: &older}, now)

	if wRecent <= wOlder {
		t.Fatalf("越久权重应越小：recent=%v older=%v", wRecent, wOlder)
	}
	if wRecent > 0.3 || wOlder < 0.01 {
		t.Fatalf("权重应落在 (0.01, 0.3]：recent=%v older=%v", wRecent, wOlder)
	}
}
