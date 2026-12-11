package feed

// 活动详情补全的测试。
//
// 最要紧的一条：**补全必须合并 payload，不能整体覆盖**。
// 详情接口不含 addr / scope / typeName / tagNames，直接 Upsert
// 会把这些列表字段全抹掉——这是本功能最容易写错的地方。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform/biztime"
)

// seedListActivity 造一条「列表已灌入」的活动（无正文、无报名截止）。
func seedListActivity(t *testing.T, svc *Service, ctx context.Context, sid int64) {
	t.Helper()
	now := svc.Now()
	it, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    sid,
		Title:       "【资】职业规划大赛活动",
		Summary:     "", // 列表接口无正文
		CoverURL:    "https://file.sicau.edu.cn/x.jpg",
		PublishedAt: now.Add(-2 * time.Hour),
		StartAt:     now.Add(-2 * time.Hour),
		// 列表接口 signupEndTime 为空
		Extra: map[string]any{
			"addr":              "线上",
			"typeName":          "创新创业类",
			"tagNames":          []string{"PU活动"},
			"allowCollegeNames": []string{"资源学院"},
		},
	})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
}

// TestDetailMergesPayloadNotOverwrite 验证补全不会抹掉列表字段。
//
// 这是本功能的核心约束：详情接口只有 description / signupEndTime /
// realPeriod，没有 addr / typeName / tagNames / allowCollegeNames。
// 如果实现成「用详情重建 payload」，那些字段会全丢。
func TestDetailMergesPayloadNotOverwrite(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID:    "100381522",
		Description:   "活动目的：帮助同学们树立科学职业观。",
		SignupEndTime: "2026-12-14 23:59:00",
		RealPeriod:    "0.50",
		StatusName:    "报名中",
	})
	if err != nil {
		t.Fatalf("补全失败：%v", err)
	}

	it, err := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if err != nil {
		t.Fatalf("取回失败：%v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(it.Payload, &payload); err != nil {
		t.Fatalf("payload 非法：%v", err)
	}

	// 列表字段必须还在
	if payload["addr"] != "线上" {
		t.Fatalf("addr 被抹掉了：%v", payload["addr"])
	}
	if payload["typeName"] != "创新创业类" {
		t.Fatalf("typeName 被抹掉了：%v", payload["typeName"])
	}
	if _, ok := payload["allowCollegeNames"]; !ok {
		t.Fatal("allowCollegeNames 被抹掉了")
	}
	if _, ok := payload["tagNames"]; !ok {
		t.Fatal("tagNames 被抹掉了")
	}

	// 详情字段必须补上
	if payload["realPeriod"] != "0.50" {
		t.Fatalf("realPeriod 未补上：%v", payload["realPeriod"])
	}
	if payload["statusName"] != "报名中" {
		t.Fatalf("statusName 未补上：%v", payload["statusName"])
	}
	if _, ok := payload["signupEndTime"]; !ok {
		t.Fatal("signupEndTime 未补上")
	}
	// 已补详情的标记
	if payload["detailLoaded"] != true {
		t.Fatalf("应标记 detailLoaded，实际 %v", payload["detailLoaded"])
	}
}

// TestDetailFillsSignupEndAndLayer 验证补全后分层排序生效。
//
// 这是补详情的**主要目的**：列表接口 signupEndTime 为空，
// 所有二课帖都落 layer 2；补了详情才能进 layer 1（临期最活跃）。
func TestDetailFillsSignupEndAndLayer(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	before, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if before.SignupEndAt != nil {
		t.Fatal("列表阶段不该有 signupEndAt")
	}
	now := svc.Now()
	if l := LayerOf(before, now); l != LayerNormal {
		t.Fatalf("列表阶段应落 LayerNormal，实际 %v", l)
	}

	// 补一个「10 分钟后截止」的报名时间。
	//
	// **必须按业务时区格式化**：ParseActTime 把不带时区的时间串
	// 按东八区解析（上游就是这么给的）。若这里用 now 的本地时区格式化，
	// 在 UTC 的 CI 环境下会差 8 小时，deadline 变成「8 小时前」，
	// 于是落 LayerExpired 而不是 LayerHot。
	deadline := now.Add(10 * time.Minute).In(biztime.Zone).Format("2006-01-02 15:04:05")
	if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID:    "100381522",
		Description:   "正文",
		SignupEndTime: deadline,
	}); err != nil {
		t.Fatalf("补全失败：%v", err)
	}

	after, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if after.SignupEndAt == nil {
		t.Fatal("补全后应有 signupEndAt")
	}
	if l := LayerOf(after, now); l != LayerHot {
		t.Fatalf("补全后应落 LayerHot（临期最活跃），实际 %v", l)
	}
}

// TestDetailFillsSummaryAndSearch 验证补全后摘要与搜索生效。
func TestDetailFillsSummaryAndSearch(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	// 补全前搜「职业规划」只能命中标题
	before, _ := svc.List(ctx, Query{Keyword: "职业规划"}, "", 10)
	if len(before.Items) != 1 {
		t.Fatalf("补全前应能按标题搜到 1 条，实际 %d", len(before.Items))
	}

	if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID:  "100381522",
		Description: "本活动帮助同学们明晰个人发展方向，提升求职竞争力。",
	}); err != nil {
		t.Fatalf("补全失败：%v", err)
	}

	// 补全后正文里的词也能搜到
	after, _ := svc.List(ctx, Query{Keyword: "求职竞争力"}, "", 10)
	if len(after.Items) != 1 {
		t.Fatalf("补全后应能按正文搜到 1 条，实际 %d", len(after.Items))
	}

	it, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if it.Summary == "" {
		t.Fatal("补全后应有摘要")
	}
}

// TestDetailNotFoundWhenActivityMissing 验证活动不在流里时报错。
//
// 补全是「改已有」不是「新建」：没有标题与 feed_at 建不出可用条目，
// 所以必须先回灌列表。
func TestDetailNotFoundWhenActivityMissing(t *testing.T) {
	svc, _ := newSubmitService()
	err := svc.SubmitActivityDetail(context.Background(), ActivityDetailInput{
		UpstreamID:  "999999999",
		Description: "x",
	})
	if err == nil {
		t.Fatal("活动不在流里应报错")
	}
	if !errors.Is(err, ErrDetailTargetNotFound) {
		t.Fatalf("应返回 ErrDetailTargetNotFound，实际 %v", err)
	}
}

// TestDetailRejectsBadID 验证非法 id。
func TestDetailRejectsBadID(t *testing.T) {
	svc, _ := newSubmitService()
	ctx := context.Background()

	for _, bad := range []string{"", "abc", "-1", "0"} {
		err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{UpstreamID: bad})
		if err == nil {
			t.Fatalf("id=%q 应报错", bad)
		}
		if !errors.Is(err, ErrInvalidActivity) {
			t.Fatalf("id=%q 应返回 ErrInvalidActivity，实际 %v", bad, err)
		}
	}
}

// TestDetailKeepsSignupEndWhenNotProvided 验证详情没给报名截止时保留原值。
func TestDetailKeepsSignupEndWhenNotProvided(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	now := svc.Now()
	deadline := now.Add(30 * time.Minute).In(biztime.Zone).Format("2006-01-02 15:04:05")

	// 第一次补全带上报名截止
	if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID: "100381522", Description: "第一次", SignupEndTime: deadline,
	}); err != nil {
		t.Fatalf("第一次补全失败：%v", err)
	}
	first, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if first.SignupEndAt == nil {
		t.Fatal("第一次补全后应有 signupEndAt")
	}
	want := *first.SignupEndAt

	// 第二次补全不带报名截止：不该清空
	if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID: "100381522", Description: "第二次",
	}); err != nil {
		t.Fatalf("第二次补全失败：%v", err)
	}
	second, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if second.SignupEndAt == nil {
		t.Fatal("第二次补全不该清空 signupEndAt")
	}
	if !second.SignupEndAt.Equal(want) {
		t.Fatalf("signupEndAt 不该被改：原 %v，现 %v", want, *second.SignupEndAt)
	}
}

// TestDetailIsIdempotent 验证重复补全不产生重复条目。
func TestDetailIsIdempotent(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	for i := 0; i < 3; i++ {
		if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
			UpstreamID: "100381522", Description: "正文",
		}); err != nil {
			t.Fatalf("第 %d 次补全失败：%v", i+1, err)
		}
	}
	items, _, _ := repo.List(ctx, Query{}, Cursor{}, 10)
	if len(items) != 1 {
		t.Fatalf("重复补全应只有 1 条，实际 %d", len(items))
	}
}

// TestDetailSearchTextMasked 验证补全后的搜索索引不含联系方式。
//
// 与批量回灌同口径：正文里的手机号不能进 search_text。
func TestDetailSearchTextMasked(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()
	seedListActivity(t, svc, ctx, 100381522)

	if err := svc.SubmitActivityDetail(ctx, ActivityDetailInput{
		UpstreamID:  "100381522",
		Description: "活动负责人李同学:15640845905，欢迎参加。",
	}); err != nil {
		t.Fatalf("补全失败：%v", err)
	}

	it, _ := repo.FindBySource(ctx, SourceSecondclassPost, 100381522)
	if contains(it.SearchText, "15640845905") {
		t.Fatalf("搜索索引不该含手机号：%q", it.SearchText)
	}
	if contains(it.Summary, "15640845905") {
		t.Fatalf("摘要不该含手机号：%q", it.Summary)
	}
}

// contains 是 strings.Contains 的小包装，避免本文件再多一个 import。
func contains(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
