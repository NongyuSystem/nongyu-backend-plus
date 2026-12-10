package feed

// 检索场景不该被「过期」过滤掉的回归测试。
//
// ## 这个 bug 是怎么来的
//
// 最初 `expires_at` 过滤是无条件的（在 SQL 的固定条件里）。拿 2018 年的
// 真实二课活动数据测时暴露出问题：20 条全部 endTime 已过，于是
// **搜索「篮球」返回 0 条**，而库里明明躺着两条篮球赛。
//
// 语义上的错误是：expires_at 表达「这个内容还在不在有效期内」，
// 属于**推荐场景**的判据；而检索的语义是「找出历史上存在过的内容」。
// 两者的过滤口径必须不同。
//
// 现在两条路径都改对了：无搜索才加 expires_at 条件，有搜索不加。

import (
	"context"
	"testing"
	"time"
)

// TestSearchFindsExpiredContent 验证已过期内容仍能被搜到。
func TestSearchFindsExpiredContent(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	repo := NewMemoryRepo().WithClock(func() time.Time { return now })
	svc := New(repo).WithClock(func() time.Time { return now })
	ctx := context.Background()

	// 一条 2018 年的活动（早已结束）
	past := time.Date(2018, 4, 22, 18, 0, 0, 0, time.Local)
	signup := time.Date(2018, 4, 19, 23, 30, 0, 0, time.Local)
	it, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    100000532,
		Title:       "理学院第二届专业间篮球赛",
		PublishedAt: time.Date(2018, 4, 20, 6, 30, 0, 0, time.Local),
		SignupEndAt: &signup,
		ExpiresAt:   &past,
	})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	// 无搜索：过期内容不该出现
	page, err := svc.List(ctx, Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("无搜索时过期内容应隐藏，实际 %d 条", len(page.Items))
	}

	// 有搜索：必须能搜到（这正是修复的那个 bug）
	found, err := svc.List(ctx, Query{Keyword: "篮球"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(found.Items) != 1 {
		t.Fatalf("搜索应找到 1 条已过期活动，实际 %d 条"+
			"（若为 0 说明 expires_at 又被无条件应用到了搜索路径）", len(found.Items))
	}
	if found.Items[0].Title != "理学院第二届专业间篮球赛" {
		t.Fatalf("搜到的内容不对：%q", found.Items[0].Title)
	}
}

// TestSearchStillRespectsSoftDelete 验证软删的内容即使搜索也不返回。
//
// 与「过期」不同：软删是内容不再存在，检索也不该给。
func TestSearchStillRespectsSoftDelete(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	repo := NewMemoryRepo().WithClock(func() time.Time { return now })
	svc := New(repo).WithClock(func() time.Time { return now })
	ctx := context.Background()

	it, _ := FromPost(1, "被删掉的篮球帖", "", "", "", now.Add(-time.Hour))
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := repo.MarkDeleted(ctx, it.ID, now); err != nil {
		t.Fatalf("删除失败：%v", err)
	}

	found, err := svc.List(ctx, Query{Keyword: "篮球"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(found.Items) != 0 {
		t.Fatalf("软删内容不该被搜到，实际 %d 条", len(found.Items))
	}
}
