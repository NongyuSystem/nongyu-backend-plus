package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/content/activity"
	activitystore "nongyu-backend-plus/internal/content/activity/store"
	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/platform"
)

// TestActivityWiring_FeedSyncLifecycle 验证活动发布自动双写进 feed（feed_at = starts_at），
// 下架时从 feed 软删。
func TestActivityWiring_FeedSyncLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clock := nopClock{now: now}

	feedRepo := feed.NewMemoryRepo()
	feedSvc := feed.New(feedRepo).WithClock(clock.Now)

	actSvc := activity.New(activity.Options{
		Repo:        activitystore.NewActivityMemoryRepo(clock.Now),
		ObjectStore: platform.NewMemoryObjectStore(),
		Clock:       clock,
	})
	actSvc.SetFeedHook(feedActivityAdapter{svc: feedSvc})

	start := now.Add(48 * time.Hour)
	end := now.Add(72 * time.Hour)
	act, err := actSvc.Create(ctx, activity.CreateInput{
		Title:    "校园马拉松",
		Summary:  "一起跑起来",
		Location: "田径场",
		StartsAt: start,
		EndsAt:   end,
		TempSchema: []activity.FieldSpec{
			{Name: "phone", Type: activity.FieldText, Required: true, Label: "手机号"},
		},
		UniquePerUser: true,
	}, 1)
	if err != nil {
		t.Fatalf("创建活动失败：%v", err)
	}
	if _, err := actSvc.Publish(ctx, act.ID); err != nil {
		t.Fatalf("发布活动失败：%v", err)
	}

	// feed 中应出现该活动且 FeedAt == start
	it, err := feedRepo.FindBySource(ctx, feed.SourceActivity, act.ID)
	if err != nil {
		t.Fatalf("发布后 feed 应存在活动条目：%v", err)
	}
	if !it.FeedAt.Equal(start) {
		t.Fatalf("活动流条目 FeedAt 不符：%+v", it)
	}

	// 下架后 feed 列表不再返回该活动
	if _, err := actSvc.Unpublish(ctx, act.ID); err != nil {
		t.Fatalf("下架活动失败：%v", err)
	}
	page, err := feedSvc.List(ctx, feed.Query{Source: feed.SourceActivity}, "", 10)
	if err != nil {
		t.Fatalf("feed.List 失败：%v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("下架活动后 feed 列表应为空，实际 %d 条", len(page.Items))
	}
}

// TestActivityWiring_SessionRoutesRequireAuth 验证未登录写活动临时记录被拦为 401。
func TestActivityWiring_SessionRoutesRequireAuth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := New(config.Config{
		Addr:    "127.0.0.1:0",
		AuthKey: "test-auth-key-for-activity-wiring",
	}, logger)
	if err != nil {
		t.Fatalf("app.New 失败：%v", err)
	}
	defer func() { _ = a.Shutdown(2 * time.Second) }()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/activities/1/records"},
		{http.MethodGet, "/activities/1/records/me"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录期望 401，实际 %d", tc.method, tc.path, rec.Code)
		}
	}
}
