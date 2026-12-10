package feed

import (
	"context"
	"time"

	"nongyu-backend-plus/internal/content"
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
	//
	// **只用于可信来源**（帖子/公告这类本仓自己管理的对象，源对象被编辑时
	// 应该跟着变）。客户端回灌必须用 InsertOnly——见下面的理由。
	Upsert(ctx context.Context, it *Item) error

	// InsertOnly 只新增、不覆盖：已存在时不做任何修改，只累加 conflict_count。
	//
	// ## 为什么回灌不能用 Upsert
	//
	// 回灌内容全部来自客户端，后端零出站、无法核实真伪。用 Upsert 的话，
	// 谁先写入谁定内容——第二个人提交同一个 upstream id 就能**改写**
	// 已有条目的标题、时间、正文、联系方式。攻击者只需一次提交，
	// 就能把一条真实活动改成「免费领钱，加群 X」。
	//
	// InsertOnly 把「首次入库」变成不可撤销的事实：投毒一次只能污染一条
	// 且无法反复改写。代价是官方改了活动信息我们同步不到——这个代价
	// 由管理员人工核对补上（见 ReviewStatus）。
	//
	// 返回 (inserted, conflictCount)：
	//   - inserted=true  本次是新增
	//   - inserted=false 已存在，本次被忽略（内容一字未改）
	//   - conflictCount 该条目累计被重复提交的次数
	InsertOnly(ctx context.Context, it *Item) (inserted bool, conflictCount int, err error)

	// List 按 Query 取一页。
	//
	// after 为游标（FeedAt + ID + Pinned），零值表示第一页。
	// 返回的 items 已按 (pinned DESC, feed_at DESC, id DESC) 排好序。
	// hasMore 表示还有下一页（实现多取一条来判断，避免 count 查询）。
	List(ctx context.Context, q Query, after Cursor, limit int) (items []*Item, hasMore bool, err error)

	// FindByID 取单条（含已软删，供详情与归属判定）。
	FindByID(ctx context.Context, id int64) (*Item, error)

	// FindBySource 按 (来源类型, 上游 id) 取单条。
	//
	// 详情补全需要它：先读出已有条目，把详情字段合并进原 payload，
	// 而不是整体覆盖（那会抹掉列表写入的 addr/scope/typeName 等字段）。
	// 不存在返回 ErrNotFound。
	FindBySource(ctx context.Context, st SourceType, sourceID int64) (*Item, error)

	// MarkDeleted 软删（幂等）。源被删时调用，不物理删除。
	MarkDeleted(ctx context.Context, id int64, at time.Time) error

	// DeleteBySource 按来源软删：源对象在各自域里被删时，流里对应行要跟着下架。
	DeleteBySource(ctx context.Context, st SourceType, sourceID int64, at time.Time) error

	// ListHot 按热度取一页。
	//
	// 保留 LayerPinned(0) < LayerHot(1) < LayerNormal(2) < LayerCold(3) 分层与过期过滤；
	// 在 LayerNormal(2) 内按 hot_score DESC, feed_at DESC, id DESC 排序，
	// 其余层按 feed_at DESC, id DESC 排序。
	ListHot(ctx context.Context, q Query, after HotCursor, limit int) (items []*Item, hasMore bool, err error)

	// UpdateMetricsBySource 按来源同步四维互动计数并按共用公式重算 hot_score。
	// 目标行不存在或已删时返回 nil（幂等旁路）。
	UpdateMetricsBySource(ctx context.Context, st SourceType, sourceID int64, m content.Metrics, now time.Time) error

	// IncrementClick 对未删行 click_count + 1 并重算 hot_score，返回更新后的条目。
	// 不存在或已删返回 ErrNotFound。
	IncrementClick(ctx context.Context, id int64, now time.Time) (*Item, error)

	// RecomputeHotScores 批量重算 feed_at >= now - window 的未删行 hot_score，返回更新行数。
	// window <= 0 时重算全部未删行。
	RecomputeHotScores(ctx context.Context, now time.Time, window time.Duration) (int64, error)
}

// Cursor 是流的分页游标。
//
// 四元组 (Layer, FeedAt, ID, Pinned) 与 SQL 的 ORDER BY 逐字对应。
//
// 为什么要有 Layer：A 方案引入分层排序后，同一行在不同时刻可能落在不同层。
// 只按 feed_at 翻页会在跨层时重复或漏条。带上 Layer 后，
// 「翻到第 3 页」这个动作有确定的边界。
//
// 直接复用 internal/pagination 的编码（那里已处理 UnixNano 精度问题）。
type Cursor struct {
	// Layer 是 FeedAt 所属的层，0~3。
	Layer int
	// Pinned 保留以兼容旧游标（旧格式只有 pinned 维度）。
	Pinned bool
	FeedAt time.Time
	ID     int64
}

// Zero 判断是否为零值（第一页）。
func (c Cursor) Zero() bool { return c.ID == 0 && c.FeedAt.IsZero() }

// FromPagination 把共享游标转成本域游标。
//
// pagination.Cursor 只有 Time/ID/Flag 三个维度，装不下 Layer。
// 因此把 Layer 塞进 ID 的高位不可行（ID 是 int64 主键，会破坏范围）。
// 实际做法见 EncodeCursor / DecodeCursor：把 layer 编进 Flag 的扩展位。
// 这个函数只转换共有维度，Layer 由调用方另行赋值。
func FromPagination(t time.Time, id int64, pinned bool) Cursor {
	return Cursor{Pinned: pinned, FeedAt: t, ID: id}
}
