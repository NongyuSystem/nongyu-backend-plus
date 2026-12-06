package about

import (
	"context"
	"errors"
)

// ErrNotFound 表示按 id 找不到记录。
var ErrNotFound = errors.New("about: 记录不存在")

// Repo 是本域四块内容的持久化接缝。
//
// 业务域只定义接口，实现放本域的 store/ 子包（内存与 PG 两套），
// 由装配层按「配了 DATABASE_URL 就全切 PG」的既有不变式选择。
//
// 四块内容共用一个接口而不是拆四个：它们同属「关于页」这一屏，
// 读多写少、量级都很小（几十行），拆开会给装配层制造四个几乎同构的
// 构造点，收益不抵成本。将来某一块真的长大（例如历史条目上千），
// 再按块拆接口、拆仓储即可，接口拆分不影响 HTTP 形状。
type Repo interface {
	// ---------- 版本历史 ----------

	// HistoryItems 返回管理端写入的原始条目（含分组键与排序键）。
	//
	// 分组与排序在服务层用纯函数完成（GroupHistory），不在 SQL 里做：
	// 条目只有几十条，而在 Go 里排序能让内存与 PG 两套实现走同一段
	// 代码，不会出现「两套实现的排序口径悄悄分叉」。
	HistoryItems(ctx context.Context) ([]HistoryRecord, error)

	// CreateHistoryItem 新增一条历史条目。
	CreateHistoryItem(ctx context.Context, r *HistoryRecord) error
	// UpdateHistoryItem 更新一条历史条目（整段替换）；不存在返回 ErrNotFound。
	UpdateHistoryItem(ctx context.Context, r *HistoryRecord) error
	// DeleteHistoryItem 删除一条历史条目；不存在返回 ErrNotFound。
	DeleteHistoryItem(ctx context.Context, id int64) error

	// ---------- 荣誉 ----------

	// Honors 返回全部荣誉，按 (sort_order, id) 升序。
	Honors(ctx context.Context) ([]Honor, error)
	// CreateHonor 新增一条荣誉。
	CreateHonor(ctx context.Context, h *Honor) error
	// UpdateHonor 更新一条荣誉（整段替换）；不存在返回 ErrNotFound。
	UpdateHonor(ctx context.Context, h *Honor) error
	// DeleteHonor 删除一条荣誉；不存在返回 ErrNotFound。
	DeleteHonor(ctx context.Context, id int64) error

	// ---------- 开发人员 ----------

	// Contributors 返回全部人员，按 (分组权重, sort_order, id) 升序。
	Contributors(ctx context.Context) ([]Contributor, error)
	// CreateContributor 新增一名人员。
	CreateContributor(ctx context.Context, p *Contributor) error
	// UpdateContributor 更新一名人员（整段替换）；不存在返回 ErrNotFound。
	UpdateContributor(ctx context.Context, p *Contributor) error
	// DeleteContributor 删除一名人员；不存在返回 ErrNotFound。
	DeleteContributor(ctx context.Context, id int64) error

	// ---------- 协议条款 ----------

	// Agreements 返回全部条款，必需在前、可选在后，同类按 (sort_order, key)。
	Agreements(ctx context.Context) ([]Agreement, error)
	// UpsertAgreement 按 key 幂等写入（条款改版即覆盖同一条，不新增）。
	UpsertAgreement(ctx context.Context, a *Agreement) error
}

// HistoryRecord 是历史条目的写入形态。
//
// 与对外的 HistoryItem 分开：这里多了 MajorTitle（分组键）与 SortOrder
// （组内人工排序），两者都是管理端概念，不该出现在客户端契约里。
type HistoryRecord struct {
	ID          int64
	MajorTitle  string
	MajorSort   int // 大版本之间的排序权重，越小越靠前（一般为大版本号的整数部分）
	Summary     string
	VersionCode int64
	VersionName string
	Title       string
	Notes       []string
	ReleasedAt  string
	SortOrder   int // 组内排序权重，越小越靠前
}
