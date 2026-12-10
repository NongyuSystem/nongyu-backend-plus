package feed

// 写侧双写的测试：钩子被触发时流里应出现/消失对应条目。
//
// 这里测的是 feed 侧的 SyncPost / SyncAnnouncement / Remove*，
// 以及「钩子失败不 panic」这条红线。
// 领域的钩子触发点由各域自己的测试保证（post / announcement）。

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newHookService() (*Service, *MemoryRepo) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	return New(repo).WithClock(func() time.Time { return base }), repo
}

// TestSyncPostAppearsInFeed 验证帖子事件写进流后能查到。
func TestSyncPostAppearsInFeed(t *testing.T) {
	svc, _ := newHookService()
	ctx := context.Background()
	base := svc.Now()

	err := svc.SyncPost(ctx, PostEvent{
		ID:          42,
		Title:       "第一篇帖子",
		Body:        "正文内容",
		AuthorName:  "姚一飞",
		PublishedAt: base.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}

	page, err := svc.List(ctx, Query{Source: SourcePost}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(page.Items))
	}
	it := page.Items[0]
	if it.Title != "第一篇帖子" {
		t.Fatalf("标题不对：%q", it.Title)
	}
	if it.SourceID != 42 {
		t.Fatalf("source_id 应为 42，实际 %d", it.SourceID)
	}
	if it.SourceType != SourcePost {
		t.Fatalf("来源应为 post，实际 %q", it.SourceType)
	}
}

// TestSyncPostIsIdempotent 验证重复同步（例如编辑后重推）不产生重复条目。
func TestSyncPostIsIdempotent(t *testing.T) {
	svc, _ := newHookService()
	ctx := context.Background()
	base := svc.Now()

	ev := PostEvent{ID: 7, Title: "标题", Body: "正文", PublishedAt: base}
	for i := 0; i < 3; i++ {
		if err := svc.SyncPost(ctx, ev); err != nil {
			t.Fatalf("第 %d 次同步失败：%v", i+1, err)
		}
	}
	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("重复同步应只有 1 条，实际 %d", len(page.Items))
	}
}

// TestRemovePostHidesFromFeed 验证帖子删除后流里不再可见。
func TestRemovePostHidesFromFeed(t *testing.T) {
	svc, _ := newHookService()
	ctx := context.Background()

	if err := svc.SyncPost(ctx, PostEvent{
		ID: 9, Title: "会被删的帖子", Body: "x", PublishedAt: svc.Now(),
	}); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if err := svc.RemovePost(ctx, 9); err != nil {
		t.Fatalf("下架失败：%v", err)
	}

	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 0 {
		t.Fatalf("删除后不该可见，实际 %d 条", len(page.Items))
	}
	// 搜索也不该找到（软删 ≠ 过期）
	found, _ := svc.List(ctx, Query{Keyword: "会被删"}, "", 10)
	if len(found.Items) != 0 {
		t.Fatalf("删除后搜索也不该找到，实际 %d 条", len(found.Items))
	}
}

// TestSyncAnnouncementCarriesPinned 验证公告的置顶与过期时间被带上。
func TestSyncAnnouncementCarriesPinned(t *testing.T) {
	svc, _ := newHookService()
	ctx := context.Background()
	base := svc.Now()
	exp := base.Add(48 * time.Hour)

	if err := svc.SyncAnnouncement(ctx, AnnouncementEvent{
		ID:          3,
		Title:       "置顶通知",
		Body:        "重要事项",
		Pinned:      true,
		PublishedAt: base,
		ExpiresAt:   &exp,
	}); err != nil {
		t.Fatalf("同步失败：%v", err)
	}

	page, _ := svc.List(ctx, Query{Source: SourceAnnouncement}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(page.Items))
	}
	it := page.Items[0]
	if !it.Pinned {
		t.Fatal("置顶应被保留")
	}
	if it.ExpiresAt == nil || !it.ExpiresAt.Equal(exp) {
		t.Fatalf("过期时间应被保留，实际 %v", it.ExpiresAt)
	}
	// 置顶内容应排在最前（LayerPinned）
	if l := LayerOf(it, base); l != LayerPinned {
		t.Fatalf("应落在 LayerPinned，实际 %v", l)
	}
}

// TestRemoveAnnouncementHidesFromFeed 验证公告撤回后下架。
func TestRemoveAnnouncementHidesFromFeed(t *testing.T) {
	svc, _ := newHookService()
	ctx := context.Background()

	if err := svc.SyncAnnouncement(ctx, AnnouncementEvent{
		ID: 5, Title: "会被撤回的公告", PublishedAt: svc.Now(),
	}); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if err := svc.RemoveAnnouncement(ctx, 5); err != nil {
		t.Fatalf("下架失败：%v", err)
	}

	page, _ := svc.List(ctx, Query{}, "", 10)
	if len(page.Items) != 0 {
		t.Fatalf("撤回后不该可见，实际 %d 条", len(page.Items))
	}
}

// TestSyncZeroIDIsNoop 验证零 ID 被安全忽略（不写入垃圾数据）。
func TestSyncZeroIDIsNoop(t *testing.T) {
	svc, repo := newHookService()
	ctx := context.Background()

	if err := svc.SyncPost(ctx, PostEvent{ID: 0, Title: "x"}); err != nil {
		t.Fatalf("零 ID 不该报错：%v", err)
	}
	if err := svc.RemovePost(ctx, 0); err != nil {
		t.Fatalf("零 ID 下架不该报错：%v", err)
	}
	items, _, _ := repo.List(ctx, Query{}, Cursor{}, 10)
	if len(items) != 0 {
		t.Fatalf("不该写入任何内容，实际 %d 条", len(items))
	}
}

// hookPanic 是测试用的「钩子实现会 panic」的场景。
//
// 这里模拟的是适配器内部 panic——feed 侧的 SyncPost 本身不吞 panic
// （它是直接调用的方法），真正兜住 panic 的是 post/announcement 域的
// fireFeed。本测试确认的是：SyncPost 在遇到非法输入时返回 error
// 而不是 panic，避免把错误变成崩溃。
func TestSyncPostReturnsErrorNotPanic(t *testing.T) {
	svc, _ := newHookService()
	// 空标题 → BuildItem 校验失败 → 应返回 error
	err := svc.SyncPost(context.Background(), PostEvent{
		ID: 1, Title: "", PublishedAt: svc.Now(),
	})
	if err == nil {
		t.Fatal("空标题应返回 error")
	}
	if !errors.Is(err, ErrInvalidItem) {
		t.Fatalf("应返回 ErrInvalidItem，实际 %v", err)
	}
}
