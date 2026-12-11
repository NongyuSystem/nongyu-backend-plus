package announcement_test

// 公告「发布后置动作」一致性的守护测试。
//
// ## 缺陷历史（两个同源问题）
//
// 1. `Create(Publish=true)` 直接 return：**通知不发、信息流不进**。
//    「一步发布」与「存草稿→再发布」结果不同，运营勾了「立即发布」
//    只看到"发布成功"，而全体学生收不到通知、/feed 首页也没有。
//    事后无法补救：已发布公告再调 Publish 会被明确拒绝
//    （published → published 不是合法转移），只能撤回再重发，
//    而那会给全体学生再发一轮通知。
//
// 2. `Delete` 不触发 AnnouncementRemoved：/feed 里永远挂着一条
//    点进去「已删除」的僵尸条目。撤回（Revoke）下架了，删除没有。
//
// 用外部测试包：需要 import store 造内存仓储，而 store 已 import announcement。

import (
	"context"
	"testing"
	"time"

	announcement "nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/content/announcement/store"
)

// feedSpy 记录 FeedHook 收到的调用。
type feedSpy struct {
	published []int64
	removed   []int64
}

func (f *feedSpy) AnnouncementPublished(_ context.Context, a *announcement.Announcement) {
	f.published = append(f.published, a.ID)
}

func (f *feedSpy) AnnouncementRemoved(_ context.Context, id int64) {
	f.removed = append(f.removed, id)
}

// annFixedClock 是固定时钟。
type annFixedClock struct{ t time.Time }

func (c annFixedClock) Now() time.Time { return c.t }

// newAnnouncementTestSvc 造一个带 spy 的公告 Service。
func newAnnouncementTestSvc(t *testing.T) (*announcement.Service, *feedSpy) {
	t.Helper()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	repo := store.NewAnnouncementMemoryRepo(func() time.Time { return now })
	svc := announcement.New(announcement.Options{
		Repo:  repo,
		Clock: annFixedClock{t: now},
	})
	feed := &feedSpy{}
	svc.SetFeedHook(feed)
	return svc, feed
}

// 创建即发布必须进信息流（与「草稿→发布」等价）。
func TestCreate_PublishTrueSyncsFeed(t *testing.T) {
	svc, feed := newAnnouncementTestSvc(t)
	ctx := context.Background()

	a, err := svc.Create(ctx, announcement.CreateInput{
		Title: "测试公告", Body: "正文",
		Audience: announcement.Audience{Scope: announcement.AudienceAll},
		Publish:  true,
	})
	if err != nil {
		t.Fatalf("创建失败：%v", err)
	}
	if a.Status != announcement.StatusPublished {
		t.Fatalf("应为已发布，实际 %s", a.Status)
	}

	// **关键**：一步发布也必须进信息流。
	if len(feed.published) != 1 || feed.published[0] != a.ID {
		t.Fatalf("创建即发布必须同步进信息流，实际 %v", feed.published)
	}
}

// 创建为草稿则不进流。
func TestCreate_DraftDoesNotSyncFeed(t *testing.T) {
	svc, feed := newAnnouncementTestSvc(t)
	ctx := context.Background()

	_, err := svc.Create(ctx, announcement.CreateInput{
		Title: "草稿公告", Body: "正文",
		Audience: announcement.Audience{Scope: announcement.AudienceAll},
		Publish:  false,
	})
	if err != nil {
		t.Fatalf("创建失败：%v", err)
	}
	if len(feed.published) != 0 {
		t.Fatalf("草稿不该进信息流，实际 %v", feed.published)
	}
}

// 「草稿→发布」路径仍然正常（不能被重构改坏）。
func TestPublish_DraftStillSyncsFeed(t *testing.T) {
	svc, feed := newAnnouncementTestSvc(t)
	ctx := context.Background()

	a, err := svc.Create(ctx, announcement.CreateInput{
		Title: "公告", Body: "正文",
		Audience: announcement.Audience{Scope: announcement.AudienceAll},
		Publish:  false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Publish(ctx, a.ID); err != nil {
		t.Fatalf("发布失败：%v", err)
	}
	if len(feed.published) != 1 {
		t.Fatalf("发布应进信息流一次，实际 %v", feed.published)
	}
}

// 删除必须从信息流下架。
func TestDelete_RemovesFromFeed(t *testing.T) {
	svc, feed := newAnnouncementTestSvc(t)
	ctx := context.Background()

	a, err := svc.Create(ctx, announcement.CreateInput{
		Title: "公告", Body: "正文",
		Audience: announcement.Audience{Scope: announcement.AudienceAll},
		Publish:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	feed.published = nil // 重置，只看删除

	if err := svc.Delete(ctx, a.ID); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	// **关键**：删除也要下架，否则 /feed 挂着僵尸条目。
	if len(feed.removed) != 1 || feed.removed[0] != a.ID {
		t.Fatalf("删除必须从信息流下架，实际 %v", feed.removed)
	}
}

// 撤回仍然下架（不能被重构改坏）。
func TestRevoke_StillRemovesFromFeed(t *testing.T) {
	svc, feed := newAnnouncementTestSvc(t)
	ctx := context.Background()

	a, err := svc.Create(ctx, announcement.CreateInput{
		Title: "公告", Body: "正文",
		Audience: announcement.Audience{Scope: announcement.AudienceAll},
		Publish:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	feed.removed = nil

	if _, err := svc.Revoke(ctx, a.ID); err != nil {
		t.Fatalf("撤回失败：%v", err)
	}
	if len(feed.removed) != 1 {
		t.Fatalf("撤回应下架一次，实际 %v", feed.removed)
	}
}
