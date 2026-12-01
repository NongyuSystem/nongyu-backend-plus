package weather

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// Cache 是天气模块需要的缓存能力：按 key 读写 JSON。
//
// 只声明 Get/Set 两个动作，避免把 *RedisCache 的完整语义泄进业务域；
// 与 post.Cache 的抽象思路一致。
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
}

// redisCacheAdapter 把 *platform.RedisCache 适配成 Cache。
type redisCacheAdapter struct{ c *platform.RedisCache }

func (a *redisCacheAdapter) Get(ctx context.Context, key string) ([]byte, error) {
	return a.c.Get(ctx, key)
}
func (a *redisCacheAdapter) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return a.c.Set(ctx, key, value, ttl)
}

// RedisCache 构造基于 Redis 的缓存适配；c 为 nil 时返回 nil。
func RedisCache(c *platform.RedisCache) Cache {
	if c == nil {
		return nil
	}
	return &redisCacheAdapter{c: c}
}

// memoryCache 是无 Redis 时的内存兜底。
// 定时任务会覆盖写同一 key，多实例各自缓存（数据略有差异但可接受）。
type memoryCache struct {
	mu   sync.RWMutex
	data map[string][]byte
}

// NewMemoryCache 构造内存缓存。
func NewMemoryCache() Cache {
	return &memoryCache{data: make(map[string][]byte)}
}

func (m *memoryCache) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	if !ok {
		return nil, nil // 与 RedisCache 一致：未命中返回 (nil, nil)
	}
	return append([]byte(nil), v...), nil
}

func (m *memoryCache) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), value...)
	return nil
}

// getWeather 从缓存读一个校区，未命中返回 (nil, false, nil)。
func getWeather(ctx context.Context, c Cache, campus Campus) (*Weather, bool, error) {
	raw, err := c.Get(ctx, cacheKey(campus))
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	var w Weather
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, false, err
	}
	return &w, true, nil
}

// setWeather 把一个校区写入缓存。
func setWeather(ctx context.Context, c Cache, w Weather, ttl time.Duration) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return c.Set(ctx, cacheKey(w.Campus), raw, ttl)
}
