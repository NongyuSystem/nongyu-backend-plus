package feed

// 用户画像（偏好）的测试。
//
// 重点覆盖：
//   1. Score 各分量的权重关系（点击 > 互动 > 专业匹配）；
//   2. 时间衰减（半衰期 14 天）；
//   3. 冷启动计算（关键词命中 → major_match 归一化）；
//   4. 重算不覆盖已有行为数据（这是最容易写错的地方）。

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func newAffinityService() (*Service, *MemoryAffinityRepo, *MemoryRepo) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	itemRepo := NewMemoryRepo().WithClock(func() time.Time { return base })
	affRepo := NewMemoryAffinityRepo().WithClock(func() time.Time { return base })
	svc := New(itemRepo).WithClock(func() time.Time { return base })
	svc = svc.WithAffinity(AffinityOptions{
		Repo:     affRepo,
		Profiles: fakeProfile{college: "信息工程学院", major: "数据科学与大数据技术"},
		Keywords: fakeKeywords{},
	})
	return svc, affRepo, itemRepo
}

// fakeProfile 是测试用的画像提供者。
type fakeProfile struct{ college, major string }

func (f fakeProfile) CollegeAndMajor(_ context.Context, _ int64) (string, string, error) {
	return f.college, f.major, nil
}

// fakeKeywords 是测试用的关键词提供者。
type fakeKeywords struct{}

func (f fakeKeywords) KeywordsForMajor(_ context.Context, major string) ([]MajorKeyword, error) {
	if major == "数据科学与大数据技术" {
		return []MajorKeyword{
			{Keyword: "数据", Weight: 1.0},
			{Keyword: "篮球", Weight: 0.8},
		}, nil
	}
	return nil, nil
}

// ── Score 权重关系 ──────────────────────────────────────────

// TestScoreWeightsClickBeatsOthers 验证点击是最强信号。
func TestScoreWeightsClickBeatsOthers(t *testing.T) {
	// 1 次点击（click=1）应强于 1 次专业匹配（log1p(1)*0.3≈0.208）
	clickOnly := Affinity{ClickScore: 1.0}
	majorOnly := Affinity{MajorMatch: 1}
	if clickOnly.Score() <= majorOnly.Score() {
		t.Fatalf("点击(%.3f)应强于专业匹配(%.3f)",
			clickOnly.Score(), majorOnly.Score())
	}

	// 1 次互动（log1p(1)*0.5≈0.347）应强于 1 次专业匹配
	engageOnly := Affinity{EngageCount: 1}
	if engageOnly.Score() <= majorOnly.Score() {
		t.Fatalf("互动(%.3f)应强于专业匹配(%.3f)",
			engageOnly.Score(), majorOnly.Score())
	}

	// 点击应强于互动
	if clickOnly.Score() <= engageOnly.Score() {
		t.Fatalf("点击(%.3f)应强于互动(%.3f)",
			clickOnly.Score(), engageOnly.Score())
	}
}

// TestScoreZeroForEmpty 验证空偏好得分为 0。
func TestScoreZeroForEmpty(t *testing.T) {
	var a Affinity
	if a.Score() != 0 {
		t.Fatalf("空偏好得分应为 0，实际 %v", a.Score())
	}
}

// TestScoreUsesLogForCounts 验证计数类信号用 log 压缩（防某项量纲碾压）。
func TestScoreUsesLogForCounts(t *testing.T) {
	// 100 次互动的分应远小于线性累加（100*0.5=50）
	a := Affinity{EngageCount: 100}
	score := a.Score()
	expected := math.Log1p(100) * 0.5 // ≈ 2.31
	if math.Abs(score-expected) > 0.001 {
		t.Fatalf("互动分应为 log1p(100)*0.5≈%.3f，实际 %.3f", expected, score)
	}
	if score > 5 {
		t.Fatalf("log 压缩后不该线性增长，实际 %.3f", score)
	}
}

// ── 时间衰减 ────────────────────────────────────────────────

// TestDecayFactorHalfLife 验证半衰期 14 天。
func TestDecayFactorHalfLife(t *testing.T) {
	if got := decayFactor(0); got != 1.0 {
		t.Fatalf("刚发生应为 1.0，实际 %v", got)
	}
	// 14 天后应减半
	got := decayFactor(14 * 24 * time.Hour)
	if math.Abs(got-0.5) > 0.001 {
		t.Fatalf("14 天后应≈0.5，实际 %v", got)
	}
	// 28 天后应剩 1/4
	got28 := decayFactor(28 * 24 * time.Hour)
	if math.Abs(got28-0.25) > 0.001 {
		t.Fatalf("28 天后应≈0.25，实际 %v", got28)
	}
}

// TestDecayFactorNeverReachesZero 验证指数衰减不会真正归零。
func TestDecayFactorNeverReachesZero(t *testing.T) {
	got := decayFactor(365 * 24 * time.Hour)
	if got <= 0 {
		t.Fatalf("一年后衰减系数应仍为正数，实际 %v", got)
	}
	// 负的 age（未来时间）按 1.0 处理，不放大
	if f := decayFactor(-time.Hour); f != 1.0 {
		t.Fatalf("未来时间应视为 1.0，实际 %v", f)
	}
}

// ── 冷启动计算 ──────────────────────────────────────────────

// TestRecomputeAffinityColdStart 验证冷启动能算出偏好并落库。
func TestRecomputeAffinityColdStart(t *testing.T) {
	svc, affRepo, itemRepo := newAffinityService()
	ctx := context.Background()
	now := svc.Now()

	// 造两条命中「篮球」的二课帖（关键词来自 fakeKeywords）
	for i := 0; i < 2; i++ {
		it, err := BuildItem(SourceInput{
			SourceType:  SourceSecondclassPost,
			SourceID:    int64(i + 100),
			Title:       "专业间篮球赛",
			PublishedAt: now.Add(-time.Duration(i) * time.Hour),
		})
		if err != nil {
			t.Fatalf("构造失败：%v", err)
		}
		if err := itemRepo.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	list, err := svc.RecomputeAffinity(ctx, 570, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("重算失败：%v", err)
	}
	if len(list) == 0 {
		t.Fatal("应返回偏好列表")
	}

	// 二课帖应因命中关键词而 major_match > 0
	var found bool
	for _, a := range list {
		if a.SourceType == SourceSecondclassPost {
			found = true
			if a.MajorMatch == 0 {
				t.Fatalf("命中「篮球」的二课帖应有 major_match，实际 %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("列表里应包含 secondclass_post")
	}

	// 应已落库
	stored, err := affRepo.Get(ctx, 570, SourceSecondclassPost)
	if err != nil {
		t.Fatalf("读回落库数据失败：%v", err)
	}
	if stored.MajorMatch == 0 {
		t.Fatalf("落库的 major_match 不该为 0，实际 %+v", stored)
	}
}

// TestRecomputePreservesClickScore 验证重算**不覆盖**已有的行为数据。
//
// 这是最容易写错的地方：重算如果直接 Upsert 一个全新的 Affinity，
// 会把用户积累的点击分全清零。
func TestRecomputePreservesClickScore(t *testing.T) {
	svc, affRepo, _ := newAffinityService()
	ctx := context.Background()

	// 先记一些点击
	if err := affRepo.AddClick(ctx, 570, SourceAnnouncement, svc.Now(), 3.5); err != nil {
		t.Fatalf("记录点击失败：%v", err)
	}
	if err := affRepo.AddEngage(ctx, 570, SourceAnnouncement); err != nil {
		t.Fatalf("记录互动失败：%v", err)
	}

	// 再重算
	if _, err := svc.RecomputeAffinity(ctx, 570, 30*24*time.Hour); err != nil {
		t.Fatalf("重算失败：%v", err)
	}

	after, err := affRepo.Get(ctx, 570, SourceAnnouncement)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if after.ClickScore != 3.5 {
		t.Fatalf("重算不该覆盖点击分：期望 3.5，实际 %v", after.ClickScore)
	}
	if after.EngageCount != 1 {
		t.Fatalf("重算不该覆盖互动数：期望 1，实际 %d", after.EngageCount)
	}
}

// TestRecomputeWithoutProfileUsesPrior 验证没有画像时走纯先验。
func TestRecomputeWithoutProfileUsesPrior(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	itemRepo := NewMemoryRepo().WithClock(func() time.Time { return base })
	svc := New(itemRepo).WithClock(func() time.Time { return base })
	svc = svc.WithAffinity(AffinityOptions{
		Repo:     NewMemoryAffinityRepo(),
		Profiles: nil, // 没有画像
		Keywords: fakeKeywords{},
	})

	list, err := svc.RecomputeAffinity(context.Background(), 570, 0)
	if err != nil {
		t.Fatalf("无画像时重算不该失败：%v", err)
	}
	// 应返回全部 5 个来源，且全部 major_match=0
	if len(list) != len(AllSources()) {
		t.Fatalf("应返回全部 %d 个来源，实际 %d", len(AllSources()), len(list))
	}
	for _, a := range list {
		if a.MajorMatch != 0 {
			t.Fatalf("无画像时 major_match 应为 0，实际 %+v", a)
		}
	}
	// 活动应排在前面（冷启动先验最高）
	if list[0].SourceType != SourceActivity {
		t.Fatalf("按先验活动应排第一，实际 %q", list[0].SourceType)
	}
}

// TestRecomputeRequiresAffinityRepo 验证未装配时返回明确错误。
func TestRecomputeRequiresAffinityRepo(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	svc := New(NewMemoryRepo()).WithClock(func() time.Time { return base })
	// 不调 WithAffinity

	_, err := svc.RecomputeAffinity(context.Background(), 570, 0)
	if err == nil {
		t.Fatal("未装配画像时应报错")
	}
	if !errors.Is(err, ErrNoAffinityRepo) {
		t.Fatalf("应返回 ErrNoAffinityRepo，实际 %v", err)
	}
}

// ── 行为记录 ────────────────────────────────────────────────

// TestRecordClickDecaysByAge 验证点击按内容新鲜度加权。
func TestRecordClickDecaysByAge(t *testing.T) {
	svc, affRepo, itemRepo := newAffinityService()
	ctx := context.Background()
	now := svc.Now()

	// 一条刚发布的内容
	fresh, _ := BuildItem(SourceInput{
		SourceType: SourceAnnouncement, SourceID: 1, Title: "新通知",
		PublishedAt: now.Add(-time.Hour),
	})
	if err := itemRepo.Upsert(ctx, fresh); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 一条 14 天前的内容
	old, _ := BuildItem(SourceInput{
		SourceType: SourcePost, SourceID: 2, Title: "旧帖子",
		PublishedAt: now.Add(-14 * 24 * time.Hour),
	})
	if err := itemRepo.Upsert(ctx, old); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if err := svc.RecordClick(ctx, 570, fresh.ID); err != nil {
		t.Fatalf("记录新内容点击失败：%v", err)
	}
	if err := svc.RecordClick(ctx, 570, old.ID); err != nil {
		t.Fatalf("记录旧内容点击失败：%v", err)
	}

	aFresh, _ := affRepo.Get(ctx, 570, SourceAnnouncement)
	aOld, _ := affRepo.Get(ctx, 570, SourcePost)
	if aFresh.ClickScore <= aOld.ClickScore {
		t.Fatalf("新内容的点击权重(%.3f)应大于旧内容(%.3f)",
			aFresh.ClickScore, aOld.ClickScore)
	}
}

// TestRecordClickIgnoresVeryOldContent 验证过旧内容点击被忽略。
func TestRecordClickIgnoresVeryOldContent(t *testing.T) {
	svc, affRepo, itemRepo := newAffinityService()
	ctx := context.Background()
	now := svc.Now()

	// 三年前的内容：衰减后 < 0.05，应被忽略
	ancient, _ := BuildItem(SourceInput{
		SourceType: SourcePost, SourceID: 9, Title: "三年前",
		PublishedAt: now.Add(-3 * 365 * 24 * time.Hour),
	})
	if err := itemRepo.Upsert(ctx, ancient); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if err := svc.RecordClick(ctx, 570, ancient.ID); err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	_, err := affRepo.Get(ctx, 570, SourcePost)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("过旧内容的点击应被忽略（无记录），实际 err=%v", err)
	}
}

// TestRecordClickUnknownItem 验证不存在的内容返回 ErrNotFound。
func TestRecordClickUnknownItem(t *testing.T) {
	svc, _, _ := newAffinityService()
	err := svc.RecordClick(context.Background(), 570, 99999)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，实际 %v", err)
	}
}

// TestListAffinitySortedByScore 验证返回顺序按 Score 降序。
func TestListAffinitySortedByScore(t *testing.T) {
	svc, affRepo, _ := newAffinityService()
	ctx := context.Background()
	now := svc.Now()

	// 给 announcement 高分，post 低分
	if err := affRepo.AddClick(ctx, 570, SourceAnnouncement, now, 10); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := affRepo.AddClick(ctx, 570, SourcePost, now, 1); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	list, err := svc.ListAffinity(ctx, 570)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if len(list) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(list))
	}
	if list[0].SourceType != SourceAnnouncement {
		t.Fatalf("announcement 分数更高应排第一，实际 %q", list[0].SourceType)
	}
}
