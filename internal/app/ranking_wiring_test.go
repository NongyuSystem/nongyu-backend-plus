package app

import (
	"context"
	"testing"
	"time"

	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/content/post"
	poststore "nongyu-backend-plus/internal/content/post/store"
)

// TestRankingWiring_PostAndFeedSyncMetricsAndClick 验证跨域联动：
// 1. 帖子创建/点赞/收藏/评论/点击 → 旁路同步计数到 feed_items 并更新热度；
// 2. feed 点击 post 条目 → 旁路同步给 post 且受 10 分钟去重保护；
// 3. 定时重算循环能在 ctx 取消后正常退出。
func TestRankingWiring_PostAndFeedSyncMetricsAndClick(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := nopClock{now: now}

	dedup := newClickDedup(nil, clock)
	feedRepo := feed.NewMemoryRepo()
	feedSvc := feed.New(feedRepo).WithClock(clock.Now).WithAffinity(feed.AffinityOptions{
		Repo: feed.NewMemoryAffinityRepo().WithClock(clock.Now),
	})
	postSvc := post.New(post.Options{
		Repo:       poststore.NewPostMemoryRepo(clock.Now),
		Clock:      clock,
		ClickDedup: dedup,
	})
	postSvc.SetFeedHook(feedPostAdapter{svc: feedSvc})

	var d domainDeps
	wireContentRanking(feedSvc, postSvc, dedup, &d, nil)
	defer func() {
		d.cancelRankRecompute()
		select {
		case <-d.rankRecomputeDone:
		case <-time.After(time.Second):
			t.Fatal("热度重算 goroutine 未在 ctx 取消后退出")
		}
	}()

	// 1. 发帖 → 同步进 feed
	p, err := postSvc.Create(ctx, 10, post.CreateInput{Board: string(post.BoardFeedback), Title: "食堂建议", Body: "希望加菜"})
	if err != nil {
		t.Fatalf("Create post 失败：%v", err)
	}

	// 2. 点赞 + 收藏 + 评论 + 点击
	if err := postSvc.React(ctx, 20, string(post.TargetPost), p.ID, string(post.ReactionLike), true); err != nil {
		t.Fatalf("Like 失败：%v", err)
	}
	if err := postSvc.React(ctx, 20, string(post.TargetPost), p.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatalf("Favorite 失败：%v", err)
	}
	if _, err := postSvc.AddReply(ctx, 20, p.ID, "赞同"); err != nil {
		t.Fatalf("Reply 失败：%v", err)
	}
	counted, err := postSvc.RecordClick(ctx, p.ID, 20)
	if err != nil || !counted {
		t.Fatalf("首次 RecordClick 应计数：counted=%v err=%v", counted, err)
	}
	// 同用户 10 分钟内再点应防刷拦截
	counted2, err := postSvc.RecordClick(ctx, p.ID, 20)
	if err != nil || counted2 {
		t.Fatalf("重复 RecordClick 应被拦截：counted=%v err=%v", counted2, err)
	}

	// 3. feed_items 应已同步全部 4 维计数
	it, err := feedRepo.FindBySource(ctx, feed.SourcePost, p.ID)
	if err != nil {
		t.Fatalf("feed 中找不到同步的帖子：%v", err)
	}
	if it.ClickCount != 1 || it.LikeCount != 1 || it.FavoriteCount != 1 || it.ReplyCount != 1 {
		t.Fatalf("feed 计数未同步：%+v", it)
	}

	// 4. 另一用户从 feed 点击该 post 条目 → 旁路同步给 post
	if err := feedSvc.RecordClick(ctx, 30, it.ID); err != nil {
		t.Fatalf("feed.RecordClick 失败：%v", err)
	}
	pAfter, err := postSvc.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("Get post 失败：%v", err)
	}
	if pAfter.Post.ClickCount != 2 {
		t.Fatalf("feed 点击后 post.ClickCount 应为 2，实际 %d", pAfter.Post.ClickCount)
	}
}
