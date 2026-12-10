// Package clickdedup 提供点击防刷（同一用户对同一内容在 TTL 内只计 1 次）。
//
// 零业务域依赖，通过 AllowClick 方法签名结构化满足 post.ClickDedup 与 feed.ClickDedup。
// 配了 RedisCache 时走分布式 TryAcquire（跨实例防刷）；未配或 Redis 异常时退化为
// 进程内 TTL map（防刷是旁路，绝不因缓存故障阻塞点击请求）。
package clickdedup

import (
	"context"
	"sync"
	"time"
)

// Acquirer 是 RedisCache.TryAcquire 的窄投影。
type Acquirer interface {
	TryAcquire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

// Dedup 执行点击去重。
type Dedup struct {
	acquirer Acquirer
	nowFn    func() time.Time

	mu   sync.Mutex
	seen map[string]time.Time
}

// New 构造去重器。acquirer 可为 nil（退化进程内内存）；now 可为 nil（默认 time.Now）。
func New(acquirer Acquirer, now func() time.Time) *Dedup {
	if now == nil {
		now = time.Now
	}
	return &Dedup{
		acquirer: acquirer,
		nowFn:    now,
		seen:     make(map[string]time.Time),
	}
}

// AllowClick 返回 true 表示首次命中应计数，false 表示 TTL 内重复点击。
func (d *Dedup) AllowClick(ctx context.Context, key string, ttl time.Duration) bool {
	if key == "" || ttl <= 0 {
		return true
	}
	if d.acquirer != nil {
		ok, err := d.acquirer.TryAcquire(ctx, key, ttl)
		if err == nil {
			return ok
		}
		// Redis 短暂抖动时回退进程内去重，不报错阻断主路径。
	}
	return d.allowMemory(key, ttl)
}

func (d *Dedup) allowMemory(key string, ttl time.Duration) bool {
	now := d.nowFn()
	d.mu.Lock()
	defer d.mu.Unlock()

	if exp, ok := d.seen[key]; ok && now.Before(exp) {
		return false
	}
	// 条目过多时顺手清理已过期项，避免长时间运行内存无界增长。
	if len(d.seen) >= 4096 {
		for k, exp := range d.seen {
			if !now.Before(exp) {
				delete(d.seen, k)
			}
		}
	}
	d.seen[key] = now.Add(ttl)
	return true
}
