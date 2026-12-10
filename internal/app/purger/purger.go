// Package purger 提供零业务域依赖的「定期分批清理」后台循环。
//
// 用于持久层过期行清理：每次触发最多执行 maxRounds 批，每批删满 batch 才继续，
// 既能消化积压又避免单条 DELETE 长时间持锁。
package purger

import (
	"context"
	"log/slog"
	"time"
)

// PurgeFunc 执行单批清理，返回本批删除行数。
type PurgeFunc func(ctx context.Context, now time.Time, limit int) (int, error)

// Run 拉起定期清理循环，返回在 ctx 取消后关闭的 done channel。
// 启动时会立即跑一轮，不等第一个 interval。
func Run(ctx context.Context, interval time.Duration, batch, maxRounds int, logger *slog.Logger, purge PurgeFunc) <-chan struct{} {
	done := make(chan struct{})
	if purge == nil {
		close(done)
		return done
	}
	if interval <= 0 {
		interval = time.Hour
	}
	if batch <= 0 {
		batch = 1000
	}
	if maxRounds <= 0 {
		maxRounds = 20
	}

	go func() {
		defer close(done)

		purgeOnce := func() {
			total := 0
			for i := 0; i < maxRounds; i++ {
				n, err := purge(ctx, time.Now(), batch)
				if err != nil {
					if logger != nil {
						logger.Warn("清理过期缓存失败", "err", err, "already", total)
					}
					return
				}
				total += n
				if n < batch {
					break
				}
			}
			if total > 0 && logger != nil {
				logger.Info("已清理过期缓存", "rows", total)
			}
		}

		purgeOnce()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				purgeOnce()
			}
		}
	}()
	return done
}
