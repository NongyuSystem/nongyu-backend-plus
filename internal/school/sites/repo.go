package sites

import (
	"context"
	"errors"
)

// ErrNotFound 表示按 id 找不到站点。
var ErrNotFound = errors.New("sites: 站点不存在")

// Repo 是校内网站清单的持久化接缝。
//
// 三张概念表共用一份接口：站点主表、每个站点的 cookie 步骤。
// 步骤量很小（每站几步），与站点一起存，不分两张表——分开只会多一次 join，
// 而「步骤跟着站点一起改」是唯一的写入方式。
type Repo interface {
	// List 返回所有启用的站点，按 sort_order ASC, id ASC。
	List(ctx context.Context) ([]Site, error)

	// All 返回全部站点（含停用），供管理端列表使用。
	All(ctx context.Context) ([]Site, error)

	// Get 按 id 取一条；不存在返回 ErrNotFound。
	Get(ctx context.Context, id int64) (Site, error)

	// Create 新增一条，ID 由实现回填。
	Create(ctx context.Context, s *Site) error

	// Update 更新一条（名称/URL/说明/排序/启停）；不存在返回 ErrNotFound。
	Update(ctx context.Context, s *Site) error

	// Delete 删除一条及其步骤；不存在返回 ErrNotFound（或幂等亦可，调用方按幂等处理）。
	Delete(ctx context.Context, id int64) error

	// GetSteps 取某站点的 cookie 步骤，按步骤序号升序。
	GetSteps(ctx context.Context, siteID int64) ([]CookieStep, error)

	// SetSteps 整体替换某站点的步骤（先删后插）。
	SetSteps(ctx context.Context, siteID int64, steps []CookieStep) error
}
