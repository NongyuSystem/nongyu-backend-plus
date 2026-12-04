package sites

import (
	"context"
	"errors"
)

// ErrNotFound 表示按 id 找不到站点。
var ErrNotFound = errors.New("sites: 站点不存在")

// Repo 是校内网站清单的持久化接缝。
//
// 两张表：站点主表 + 每个站点的请求链路 steps。
// steps 记录「后端怎么跑一遍拿到这个站的 cookie」——按序发 HTTP 请求、
// 收集 Set-Cookie。cookie 值本身**不入库**，只缓存（Redis）。
type Repo interface {
	// List 返回所有启用的站点，按 sort_order ASC, id ASC。
	List(ctx context.Context) ([]Site, error)
	// All 返回全部站点（含停用），供管理端列表使用。
	All(ctx context.Context) ([]Site, error)
	// Get 按 id 取一条；不存在返回 ErrNotFound。
	Get(ctx context.Context, id int64) (Site, error)
	// Create 新增一条，ID 由实现回填。
	Create(ctx context.Context, s *Site) error
	// Update 更新一条；不存在返回 ErrNotFound。
	Update(ctx context.Context, s *Site) error
	// Delete 删除一条及其步骤。
	Delete(ctx context.Context, id int64) error

	// GetSteps 取某站点的请求链路，按序号升序。
	GetSteps(ctx context.Context, siteID int64) ([]Step, error)
	// SetSteps 整体替换某站点的请求链路。
	SetSteps(ctx context.Context, siteID int64, steps []Step) error
}
