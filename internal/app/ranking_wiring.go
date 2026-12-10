package app

import (
	"context"
	"log/slog"
	"time"

	"nongyu-backend-plus/internal/app/clickdedup"
	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/platform"
)

const (
	// hotScoreRecomputeInterval 是后台批量重算热度分的周期（10 分钟）。
	// 既能让时间衰减平滑生效，又不会对数据库造成持续压力。
	hotScoreRecomputeInterval = 10 * time.Minute
	// hotScoreRecomputeWindow 是每次重算覆盖的时间窗（最近 30 天）。
	hotScoreRecomputeWindow = 30 * 24 * time.Hour
)

// newClickDedup 构造点击防刷去重器：有 RedisCache 时走分布式 TryAcquire，
// 否则退化为进程内 TTL map（避免 typed-nil）。
func newClickDedup(rc *platform.RedisCache, clock platform.Clock) *clickdedup.Dedup {
	var acq clickdedup.Acquirer
	if rc != nil {
		acq = rc
	}
	var nowFn func() time.Time
	if clock != nil {
		nowFn = clock.Now
	}
	return clickdedup.New(acq, nowFn)
}

// wireContentRanking 接通 post 与 feed 的热度计数双向旁路同步，并启动定时重算循环。
func wireContentRanking(feedSvc *feed.Service, postSvc *post.Service, dedup *clickdedup.Dedup, d *domainDeps, logger *slog.Logger) {
	if feedSvc != nil {
		feedSvc.WithClickDedup(dedup)
	}
	if feedSvc != nil && postSvc != nil {
		// post 互动计数变化 → 旁路同步给 feed_items
		postSvc.SetFeedMetricsHook(func(ctx context.Context, postID int64, m content.Metrics) {
			if err := feedSvc.SyncMetrics(ctx, feed.SourcePost, postID, m); err != nil && logger != nil {
				logger.Warn("同步帖子互动计数到内容流失败", "postId", postID, "err", err)
			}
		})
		// feed 点击 post 条目 → 旁路记入帖子点击数
		feedSvc.WithPostClickHook(func(ctx context.Context, postID, userID int64) {
			if _, err := postSvc.RecordClick(ctx, postID, userID); err != nil && logger != nil {
				logger.Warn("同步内容流点击到帖子失败", "postId", postID, "userId", userID, "err", err)
			}
		})
	}

	if postSvc == nil && feedSvc == nil {
		return
	}
	rctx, cancel := context.WithCancel(context.Background())
	d.cancelRankRecompute = cancel
	d.rankRecomputeDone = runHotScoreRecompute(rctx, hotScoreRecomputeInterval, hotScoreRecomputeWindow, postSvc, feedSvc, logger)
}

// runHotScoreRecompute 定期重算最近 window 内的帖子与信息流热度分。
// 不在启动瞬间立即跑（迁移与写入已初始化 hot_score），按 ticker 周期运行，ctx 取消即退出。
func runHotScoreRecompute(ctx context.Context, interval, window time.Duration, postSvc *post.Service, feedSvc *feed.Service, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				if postSvc != nil {
					if n, err := postSvc.RecomputeHotScores(runCtx, window); err != nil && logger != nil {
						logger.Warn("重算帖子热度分失败", "err", err)
					} else if n > 0 && logger != nil {
						logger.Debug("已重算帖子热度分", "rows", n)
					}
				}
				if feedSvc != nil {
					if n, err := feedSvc.RecomputeHotScores(runCtx, window); err != nil && logger != nil {
						logger.Warn("重算内容流热度分失败", "err", err)
					} else if n > 0 && logger != nil {
						logger.Debug("已重算内容流热度分", "rows", n)
					}
				}
				cancel()
			}
		}
	}()
	return done
}
