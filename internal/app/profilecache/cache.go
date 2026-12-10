// Package profilecache 提供按 userID 短时缓存「学籍画像摘要（学院/年级）」的能力。
//
// 仅依赖 internal/platform 接口，不依赖任何业务域，供装配层在公告读者视图等场景复用。
package profilecache

import (
	"context"
	"sync"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// defaultTTL 是画像短缓存的生存期：转专业/升年级属低频事件，5 分钟可显著降低读放大。
const defaultTTL = 5 * time.Minute

// Resolver 按 userID 解析学籍画像摘要；查不到或失败返回 false（fail-closed）。
type Resolver func(ctx context.Context, userID int64) (platform.StudentBrief, bool)

// New 构造带 5 分钟内存缓存的 Resolver；任一仓储为 nil 返回 nil。
func New(users platform.UserRepo, briefs platform.StudentBriefReader) Resolver {
	if users == nil || briefs == nil {
		return nil
	}
	c := &cache{m: map[int64]entry{}}
	return func(ctx context.Context, userID int64) (platform.StudentBrief, bool) {
		if e, ok := c.get(userID); ok {
			return e.brief, e.found
		}
		// 第一跳：userID → 学号。查不到（或非学生账号）缓存「无画像」。
		u, err := users.ByID(ctx, userID)
		if err != nil || u.StudentNo == "" {
			c.put(userID, entry{found: false})
			return platform.StudentBrief{}, false
		}
		// 第二跳：学号 → 画像。DB 抖动等失败不缓存，避免用户 5 分钟内看不到定向内容。
		b, err := briefs.Brief(ctx, u.StudentNo)
		if err != nil {
			return platform.StudentBrief{}, false
		}
		c.put(userID, entry{brief: b, found: true})
		return b, true
	}
}

type entry struct {
	brief platform.StudentBrief
	found bool
	at    time.Time
}

type cache struct {
	mu sync.RWMutex
	m  map[int64]entry
}

func (c *cache) get(userID int64) (entry, bool) {
	c.mu.RLock()
	e, ok := c.m[userID]
	c.mu.RUnlock()
	if !ok || time.Since(e.at) > defaultTTL {
		return entry{}, false
	}
	return e, true
}

func (c *cache) put(userID int64, e entry) {
	e.at = time.Now()
	c.mu.Lock()
	c.m[userID] = e
	c.mu.Unlock()
}
