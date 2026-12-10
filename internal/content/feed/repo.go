package feed

import (
	"context"
	"time"
)

// Repo 是流内容的持久化接口。
//
// 与 content/post 一样：接口在域内、实现放 store/ 子包。
// **权限与会话判断不在 repo 层**——这里只做「按条件取数据」。
type Repo interface {
	// Upsert 按 (source_type, source_id) 幂等写入一条，并回填 ID。
	//
	// 幂等的意义：同一个源对象重复同步只更新不新增。
	// 这是「客户端反复回灌同一批数据」不产生重复条目的根。
	Upsert(ctx context.Context, it *Item) error

	// List 按 Query 取一页。
	//
	// after 为游标（FeedAt + ID + Pinned），零值表示第一页。
	// 返回的 items 已按 (pinned DESC, feed_at DESC, id DESC) 排好序。
	// hasMore 表示还有下一页（实现多取一条来判断，避免 count 查询）。
	List(ctx context.Context, q Query, after Cursor, limit int) (items []*Item, hasMore bool, err error)

	// FindByID 取单条（含已软删，供详情与归属判定）。
	FindByID(ctx context.Context, id int64) (*Item, error)

	// MarkDeleted 软删（幂等）。源被删时调用，不物理删除。
	MarkDeleted(ctx context.Context, id int64, at time.Time) error

	// DeleteBySource 按来源软删：源对象在各自域里被删时，流里对应行要跟着下架。
	DeleteBySource(ctx context.Context, st SourceType, sourceID int64, at time.Time) error
}

// Cursor 是流的分页游标。
//
// 三元组 (Pinned, FeedAt, ID) 与 SQL 的 ORDER BY 逐字对应。
// 直接复用 internal/pagination 的编码（那里已经处理了 UnixNano 精度问题），
// 这里只是给它一个语义化的类型名，避免参数到处传裸 pagination.Cursor。
type Cursor struct {
	Pinned bool
	FeedAt time.Time
	ID     int64
}

// Zero 判断是否为零值（第一页）。
func (c Cursor) Zero() bool { return c.ID == 0 && c.FeedAt.IsZero() }

// FromPagination 把共享游标转成本域游标。
func FromPagination(t time.Time, id int64, pinned bool) Cursor {
	return Cursor{Pinned: pinned, FeedAt: t, ID: id}
}
