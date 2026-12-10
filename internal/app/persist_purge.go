package app

// 教务缓存持久层的定期清理。
//
// ## 为什么需要清理
//
// 持久层按数据分级设置保留期（稳定类 180 天、其它 30 天），
// 但「设置保留期」和「真的删掉」是两件事：写入时算好 expires_at，
// 还需要有人定期把过期行删掉，否则表只增不减。
//
// ## 为什么用 ticker 而不是引 cron
//
// 本仓已有同样模式（审计 flush 用的就是 ticker），为一个定时器引入
// cron 依赖不值得。Go 标准库的 time.Ticker 足够：单进程、单循环、
// 启动即跑、退出时随 ctx 取消。
//
// ## 为什么分批删
//
// 数据量大时一次性 DELETE 会长时间持锁，影响正常读写。
// 清理是后台任务，慢一点没关系，每轮删一批、下轮继续。

import (
	"context"
	"log/slog"
	"time"

	"nongyu-backend-plus/internal/school/jiaowu"
)

const (
	// persistPurgeInterval 是清理周期。
	//
	// 1 小时足够：保留期以「天」计，晚删一小时没有任何实际影响，
	// 而频繁扫描纯属浪费。
	persistPurgeInterval = time.Hour

	// persistPurgeBatch 是每轮最多删多少行。
	//
	// 1000 行是经验值：既不会让单条 DELETE 持锁过久，也不至于
	// 清理速度跟不上写入速度（正常写入量远低于每小时 1000 条过期）。
	persistPurgeBatch = 1000

	// persistPurgeMaxRounds 是单次触发最多连续删几批。
	//
	// 首次上线时库里可能积压大量过期行，一次只删 1000 条要删很久。
	// 给一个上限（1000 × 20 = 2 万条/轮）既能在几轮内消化积压，
	// 又不会让单次触发长时间占用连接。
	persistPurgeMaxRounds = 20
)

// runPersistPurge 拉起定期清理循环，返回在 ctx 取消后关闭的 done channel。
//
// 启动时**先跑一轮**（不等第一个 tick）：这样积压能立刻开始消化，
// 而不是白等一小时。
func runPersistPurge(ctx context.Context, store jiaowu.PersistStore, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)

		purgeOnce := func() {
			total := 0
			for i := 0; i < persistPurgeMaxRounds; i++ {
				n, err := store.PurgeExpired(ctx, time.Now(), persistPurgeBatch)
				if err != nil {
					// 失败只记录，下个周期再试。清理失败不影响读写，
					// 顶多是表暂时胖一点。
					logger.Warn("清理过期缓存失败", "err", err, "already", total)
					return
				}
				total += n
				// 这批没删满，说明已经没有更多过期行了，提前结束。
				if n < persistPurgeBatch {
					break
				}
			}
			if total > 0 {
				logger.Info("已清理过期缓存", "rows", total)
			}
		}

		purgeOnce()

		ticker := time.NewTicker(persistPurgeInterval)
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
