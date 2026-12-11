// Package feed 是「统一内容流」：把二课帖子、学校通知、农屿活动、用户帖子、
// 广告合并成一条按时间倒序的混合时间线，支持游标翻页、筛选与搜索。
//
// ## 为什么物化一张表而不是实时 UNION
//
// 五个源的排序语义、生命周期、字段结构都不同（详见 migrations/0020_feed.sql）。
// 实时 UNION 每次翻页要扫五张表、各带自己的排序键，且无法为「混合排序 + 全文
// 搜索」建统一索引——分页与搜索都会退化成全表扫。物化后只有一张表一套索引。
//
// 代价是「源变了要同步」。本库源在写路径双写（见 sync.go），
// 外部源（二课帖子）由客户端回灌——这与 secondclass 的「客户端执行器」哲学一致。
//
// ## 为什么 activity / ad 现在只有接口没有实现
//
// 农屿活动和广告的字段结构尚未定（维护者明确「留好接口以后做」）。
// SourceType 与 sync 入口已就位，将来补一个 adapter 即可，不需要改动
// 流本身、排序、分页、搜索——这正是把「源差异」关在 adapter 里的目的。
package feed

import (
	"errors"
	"strings"
	"time"
)

// SourceType 是内容来源的闭集。
//
// 与 migrations/0020_feed.sql 的 CHECK 约束、以及下面的 sourceSpecs 必须逐字一致。
// feed_source_test.go 会锁住这三处不漂移。
type SourceType string

const (
	// AnonymousDisplayName 是匿名帖在信息流里的固定展示名。
	//
	// 用常量而不是各处手写字符串：它是**对外可见的固定文案**，
	// 客户端可能按它做判断（比如不显示头像）。散在各处改一处漏一处
	// 就会出现「有的匿名帖显示『匿名』有的显示『匿名用户』」。
	//
	// 与 privacy.go 的关系：那里规定展示名只能取 nickname 或「用户<id>」；
	// 匿名是更进一步的用户意愿，连 nickname 也不给。
	AnonymousDisplayName = "匿名用户"

	// SourceSecondclassPost 二课平台帖子。外部源：由客户端回灌。
	SourceSecondclassPost SourceType = "secondclass_post"
	// SourceAnnouncement 学校通知。本库源：announcements 表双写。
	SourceAnnouncement SourceType = "announcement"
	// SourceActivity 农屿活动。本库源：activities 表双写。
	SourceActivity SourceType = "activity"
	// SourcePost 农屿用户帖子。本库源：posts 表双写。
	SourcePost SourceType = "post"
	// SourceAd 广告。**尚未实现**，字段结构待定。
	SourceAd SourceType = "ad"
)

// sourceSpec 描述一个来源的可流化能力。
type sourceSpec struct {
	// implemented 表示该源是否已接入同步。
	// false 的源仍可被筛选（客户端传 source=activity 不报错），
	// 只是永远查不到数据——这比「传了合法值却报 400」更不容易误导。
	implemented bool
	// requiresAuth 表示该源的内容是否按用户隔离（当前全部否，预留）。
	requiresAuth bool
	// userState 表示该源是否含「随浏览者变化」的字段。
	//
	// 这个字段存在是因为二课活动踩过的坑：ActList 里 canJoin/collectFlag 等
	// 字段是按人不同的，放进全局流会串数据。feed 只存**公共可见**部分，
	// 用户态永远留在各自的私有缓存里，不进口流。
	userState bool
}

// sourceSpecs 是来源能力表。
var sourceSpecs = map[SourceType]sourceSpec{
	SourcePost:            {implemented: true},
	SourceAnnouncement:    {implemented: true},
	SourceSecondclassPost: {implemented: true},
	SourceActivity:        {implemented: true},
	SourceAd:              {implemented: false}, // 字段待定
}

// AllSources 返回全部合法来源（供筛选白名单与文档核对）。
func AllSources() []SourceType {
	return []SourceType{
		SourceSecondclassPost,
		SourceAnnouncement,
		SourceActivity,
		SourcePost,
		SourceAd,
	}
}

// ParseSource 解析来源字符串。
//
// **不宽容匹配**：大小写不符、空串、未知名一律返回 false。
// 与 secondclass.ParseDataType 同一口径——宽容匹配会让拼错的筛选条件
// 静默退化成「不过滤」，用户以为筛了其实没筛。
func ParseSource(s string) (SourceType, bool) {
	st := SourceType(strings.TrimSpace(s))
	if _, ok := sourceSpecs[st]; !ok {
		return "", false
	}
	return st, true
}

// IsImplemented 报告该来源是否已接入（未接入的源可筛选但无数据）。
func (s SourceType) IsImplemented() bool {
	if spec, ok := sourceSpecs[s]; ok {
		return spec.implemented
	}
	return false
}

// Item 是流里的一条内容。
type Item struct {
	ID         int64
	SourceType SourceType
	SourceID   int64

	Title    string
	Summary  string
	CoverURL string

	// FeedAt 是归一后的排序时间（活动用开始时间、广告用投放时间、其余用发布时间）。
	FeedAt time.Time

	// Pinned 置顶。与 FeedAt、ID 一起构成三元组游标。
	Pinned bool

	// ExpiresAt 过期时刻；nil 表示长期有效。查询时过滤，不物理删除。
	ExpiresAt *time.Time

	// SignupEndAt 是二课帖的报名截止时刻（其它来源恒为 nil）。
	//
	// 单独一列而不是留在 payload 里：判层与过滤都要拿它和 now 比较，
	// 在 JSONB 上比较会让查询退化成顺序扫描（见 migrations/0021）。
	SignupEndAt *time.Time

	// SearchText 参与搜索的可读文本（标题 + 摘要 + 正文摘录）。
	SearchText string

	// Payload 是来源特有字段（活动地点、广告计费方式等）。
	// 用 json.RawMessage 而非强类型：五种源字段差异大，
	// 强类型会逼着主表长出大量稀疏列。
	Payload []byte

	// Sponsored 标记推广内容（广告）。客户端据此渲染「推广」角标，
	// 也便于将来做「屏蔽广告」的开关。
	Sponsored bool

	// DeletedAt 是软删时刻；零值表示未删。
	//
	// 为什么 Item 需要它：repo.FindByID 的契约是「含已软删」（affinity 的
	// 历史统计要按 id 取到已删条目），但读者侧详情必须过滤掉。
	// 把删除状态带出来，调用方才能自行决定——否则仓储层就得为
	// 「读者视图 vs 内部视图」裂成两个方法。
	DeletedAt time.Time

	// ── 来源追踪与核对（防回灌污染，migrations/0024）────────
	//
	// 这三个字段回答「这条是谁弄进来的、可不可信」。
	// 回灌内容来自客户端、后端无法核实，所以必须能追溯。

	// FirstSubmittedBy 是首次把这条写进流的用户 id。
	//
	// 0 表示非用户提交（爬虫导入、管理端创建）。用 0 而不是指针：
	// 0 不是合法 user id，语义清晰且不引入 nil 判断。
	FirstSubmittedBy int64

	// FirstSubmittedVia 是首次入库途径：ingest（客户端回灌）/
	// crawler（爬虫导入）/ admin（管理端）。空表示未知（历史数据）。
	FirstSubmittedVia string

	// ConflictCount 是该条目被重复提交但被忽略的次数。
	//
	// 非 0 是抽查的最强信号：一条正常活动不会被很多人重复提交，
	// 被反复提交往往意味着有人在试图改动它。
	ConflictCount int

	// ReviewStatus 是管理员核对状态：pending / verified / suspicious。
	ReviewStatus string

	// ReviewedBy / ReviewedAt 记录是谁在什么时候核对的（审计用）。
	ReviewedBy int64
	ReviewedAt *time.Time

	// ── 互动计数与热度分（migrations/0027_content_ranking.sql）──
	ClickCount    int
	LikeCount     int
	FavoriteCount int
	ReplyCount    int
	HotScore      float64
}

// 流相关错误。
var (
	ErrInvalidSource = errors.New("feed: 未知的来源类型")
	ErrInvalidItem   = errors.New("feed: 内容条目非法")
	ErrNotFound      = errors.New("feed: 内容不存在")
)

// 首次入库途径（写进 feed_items.first_submitted_via）。
//
// 这个值决定「这条内容有多可信」：admin/crawler 是我们自己弄进来的，
// ingest 是用户声称的。管理员抽样核对时按它分优先级。
const (
	// ViaIngest 是客户端回灌（需回灌票据，内容未经核实）。
	ViaIngest = "ingest"
	// ViaCrawler 是爬虫导入（我们自己的账号抓的，可信度较高）。
	ViaCrawler = "crawler"
	// ViaAdmin 是管理端创建/导入。
	ViaAdmin = "admin"
)

// 管理员核对状态（写进 feed_items.review_status）。
const (
	// ReviewPending 是待核对：新入流的内容默认状态，
	// 也是随机抽样池的入选条件。
	ReviewPending = "pending"
	// ReviewVerified 是已核实：管理员确认与上游一致。
	ReviewVerified = "verified"
	// ReviewSuspicious 是可疑：管理员发现内容与上游不符。
	//
	// 可疑条目不物理删除也不自动下架——交由管理员决定是改还是删。
	// 自动下架会让「误判」变成不可逆事故。
	ReviewSuspicious = "suspicious"
)

// reviewStatusPending 是内部短别名，供 submit 路径使用。
const reviewStatusPending = ReviewPending

// Validate 校验并规范化一条待写入的流内容。
//
// 校验只挡**结构性错误**（缺标题、时间零值），不校验业务语义——
// 各源的业务规则属于各自 adapter 的职责。
func (it *Item) Validate() error {
	if it == nil {
		return ErrInvalidItem
	}
	it.Title = strings.TrimSpace(it.Title)
	if it.Title == "" {
		return errors.Join(ErrInvalidItem, errors.New("缺少标题"))
	}
	// 标题过长会让列表布局崩坏，也容易被用来注入大量文本。
	if len([]rune(it.Title)) > 200 {
		return errors.Join(ErrInvalidItem, errors.New("标题过长（>200 字）"))
	}
	if it.SourceType == "" {
		return errors.Join(ErrInvalidItem, errors.New("缺少 source_type"))
	}
	if _, ok := sourceSpecs[it.SourceType]; !ok {
		return errors.Join(ErrInvalidSource, errors.New("未知来源 "+string(it.SourceType)))
	}
	if it.SourceID == 0 {
		return errors.Join(ErrInvalidItem, errors.New("缺少 source_id"))
	}
	if it.FeedAt.IsZero() {
		return errors.Join(ErrInvalidItem, errors.New("feed_at 不能为零值"))
	}
	// 摘要超长同样会撑坏列表；截断而不是拒绝——摘要是派生内容，不值得因此丢条目。
	it.Summary = TruncateRunes(strings.TrimSpace(it.Summary), 300)
	// 搜索文本没给时用标题兜底，否则该条永远搜不到。
	if strings.TrimSpace(it.SearchText) == "" {
		it.SearchText = it.Title
	}
	it.SearchText = TruncateRunes(it.SearchText, 4000)
	return nil
}

// TruncateRunes 按字符（不是字节）截断，避免把 UTF-8 多字节字符截半。
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// Query 是一次流查询的参数。
//
// 筛选与搜索是**两种不同的事**，这里刻意分成不同字段：
//   - 筛选（Source/Pinned/时间范围）是结构化条件，走索引；
//   - 搜索（Keyword）是自由文本，走 trgm 索引。
//
// 混成一个字段会让实现必须猜「这个值该当筛选还是当搜索词」。
type Query struct {
	// Source 为空表示不过滤来源。
	Source SourceType

	// Pinned 三态：nil 不筛、true 只看置顶、false 只看非置顶。
	// 用指针而不是两个 bool，避免「既要置顶又要非置顶」这种矛盾表达。
	Pinned *bool

	// 时间范围（按 FeedAt）。零值表示不限。
	From time.Time
	To   time.Time

	// Keyword 自由文本搜索（标题 + 摘要 + 正文摘录）。
	Keyword string

	// Limit 单页条数，调用方负责限制上限。
	Limit int
}
