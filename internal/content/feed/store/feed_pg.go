// Package store 是 feed.Repo 的 Postgres 实现。
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
)

// FeedPGRepo 是 feed.Repo 的 PG 实现。
//
// 表结构见 migrations/0020_feed.sql。与查询强相关的三个库级事实：
//   - 排序索引是 (pinned DESC, feed_at DESC, id DESC)，SQL 的 ORDER BY 必须逐字对应；
//   - 过期行不删只过滤，所以几乎是每条查询都带 expires_at 条件；
//   - 搜索走 pg_trgm（中文无分词器），可能不可用——这时退化为顺序扫描。
type FeedPGRepo struct {
	pool *pgxpool.Pool
	// nowFn 是注入的时钟。
	//
	// **不能依赖 SQL 的 now()**：那样过期判定用的是数据库服务器时间，
	// 与业务时钟（service 层注入的 now）可能不一致，测试也无法控制。
	// 本仓既有约定就是「Go 侧盖时间戳」（见 post/store 的 nowFn）。
	nowFn func() time.Time
	// trgmReady 表示搜索索引可用。
	//
	// 在构造时探测一次而不是每条查询探：探测是额外往返，
	// 而扩展是否可用在进程生命周期内不会变。
	trgmReady bool
}

// NewFeedPGRepo 构造仓储并探测 pg_trgm 是否可用。now 可为 nil（默认 time.Now）。
func NewFeedPGRepo(ctx context.Context, pool *pgxpool.Pool, now func() time.Time) (*FeedPGRepo, error) {
	if pool == nil {
		return nil, errors.New("feed: NewFeedPGRepo 需要非 nil 的 pool")
	}
	if now == nil {
		now = time.Now
	}
	r := &FeedPGRepo{pool: pool, nowFn: now}
	var ok bool
	// 探测扩展而不是探测索引：索引名可能被运维改名，
	// 扩展是否存在才是「能不能用 trgm 运算符」的真正前提。
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`).Scan(&ok)
	if err == nil && ok {
		r.trgmReady = true
	}
	return r, nil
}

// TrgmReady 报告搜索索引是否可用（供启动日志与排障）。
func (r *FeedPGRepo) TrgmReady() bool { return r.trgmReady }

// Upsert 按 (source_type, source_id) 幂等写入。
//
// 冲突时更新**所有可写字段**（标题/摘要/封面/时间/置顶/过期/搜索文本/payload），
// 因为源对象可能被编辑。唯独不改 created_at——它是「首次进入流」的锚点。
func (r *FeedPGRepo) Upsert(ctx context.Context, it *feed.Item) error {
	if it == nil {
		return feed.ErrInvalidItem
	}
	if err := it.Validate(); err != nil {
		return err
	}

	const q = `
INSERT INTO feed_items (
    source_type, source_id, title, summary, cover_url,
    feed_at, pinned, expires_at, signup_end_at, search_text, payload,
    created_at, updated_at,
    first_submitted_by, first_submitted_via
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$13,$14)
ON CONFLICT (source_type, source_id) DO UPDATE SET
    title         = EXCLUDED.title,
    summary       = EXCLUDED.summary,
    cover_url     = EXCLUDED.cover_url,
    feed_at       = EXCLUDED.feed_at,
    pinned        = EXCLUDED.pinned,
    expires_at    = EXCLUDED.expires_at,
    signup_end_at = EXCLUDED.signup_end_at,
    search_text   = EXCLUDED.search_text,
    payload       = EXCLUDED.payload,
    updated_at    = $12
    -- created_at 刻意不在 SET 列表里：它是「首次进入流」的锚点，
    -- 被同步刷新会让「这条内容什么时候上的流」永久失真。
    --
    -- first_submitted_by / via 也不在 SET 列表里：它们记录「谁最先弄进来的」，
    -- 后一次同步覆盖会抹掉溯源信息。新行由 INSERT 填，已有行保持首次的值。
RETURNING id`

	payload := it.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	now := r.nowFn()
	var submitter any
	if it.FirstSubmittedBy > 0 {
		submitter = it.FirstSubmittedBy
	}
	var via any
	if it.FirstSubmittedVia != "" {
		via = it.FirstSubmittedVia
	}
	err := r.pool.QueryRow(ctx, q,
		string(it.SourceType), it.SourceID, it.Title, it.Summary, it.CoverURL,
		it.FeedAt, it.Pinned, it.ExpiresAt, it.SignupEndAt, it.SearchText, payload,
		now, submitter, via,
	).Scan(&it.ID)
	if err != nil {
		return fmt.Errorf("feed: upsert 失败：%w", err)
	}
	return nil
}

// InsertOnly 只新增不覆盖；已存在时只累加 conflict_count。
//
// ## 实现要点
//
// 难点是「要在一条语句里同时表达『插入成功』与『已存在则累加计数』」。
// 分两条语句会有竞态（先查存在再决定插入，两步之间被插队）。
//
// 用一条 CTE 解决：
//
//	ins  : 尝试插入。ON CONFLICT DO NOTHING，冲突时返回零行。
//	upd  : 若 ins 没返回行（即冲突），把该行的 conflict_count + 1。
//	最终 SELECT 把两条路径的结果合并，总是返回 (count, conflict_count)。
//
// 注意 ins 与 upd 之间不是互斥分支而是「ins 为空才走 upd」——
// 靠 upd 的 WHERE NOT EXISTS (SELECT 1 FROM ins) 表达。
func (r *FeedPGRepo) InsertOnly(ctx context.Context, it *feed.Item) (bool, int, error) {
	if it == nil {
		return false, 0, feed.ErrInvalidItem
	}
	if err := it.Validate(); err != nil {
		return false, 0, err
	}

	payload := it.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	now := r.nowFn()

	// via 为空时落 NULL（历史/未知来源），不要写成空字符串——
	// 空串会让「未知」与「管理端」这类语义混在一起。
	var via any
	if it.FirstSubmittedVia != "" {
		via = it.FirstSubmittedVia
	}
	var submitter any
	if it.FirstSubmittedBy > 0 {
		submitter = it.FirstSubmittedBy
	}
	review := it.ReviewStatus
	if review == "" {
		review = "pending"
	}

	const q = `
WITH ins AS (
    INSERT INTO feed_items (
        source_type, source_id, title, summary, cover_url,
        feed_at, pinned, expires_at, signup_end_at, search_text, payload,
        created_at, updated_at,
        first_submitted_by, first_submitted_via, review_status
    ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$13,$14,$15)
    ON CONFLICT (source_type, source_id) DO NOTHING
    RETURNING id, conflict_count, true AS was_inserted
), upd AS (
    UPDATE feed_items SET
        conflict_count = conflict_count + 1,
        -- 只碰 conflict_count 与 updated_at，**内容字段一个都不改**。
        -- 这是「不允许覆盖」的落点：即使有人重复提交不同内容，
        -- 库里那条的标题/时间/正文/联系方式都保持第一次的样子。
        updated_at = $12
    WHERE source_type = $1 AND source_id = $2
      AND NOT EXISTS (SELECT 1 FROM ins)
    RETURNING id, conflict_count, false AS was_inserted
)
SELECT id, conflict_count, was_inserted FROM ins
UNION ALL
SELECT id, conflict_count, was_inserted FROM upd`

	var (
		id          int64
		confN       int
		wasInserted bool
	)
	err := r.pool.QueryRow(ctx, q,
		string(it.SourceType), it.SourceID, it.Title, it.Summary, it.CoverURL,
		it.FeedAt, it.Pinned, it.ExpiresAt, it.SignupEndAt, it.SearchText, payload,
		now, submitter, via, review,
	).Scan(&id, &confN, &wasInserted)
	if err != nil {
		return false, 0, fmt.Errorf("feed: insert-only 失败：%w", err)
	}

	it.ID = id
	it.ConflictCount = confN
	return wasInserted, confN, nil
}

// layerExpr 是 SQL 侧的分层表达式，必须与 feed.LayerOf 逐字对应。
//
// 分层规则（与 Go 侧同步维护，改动时两处一起改）：
//
//	0 置顶
//	1 二课帖且报名将在 20 分钟内截止  ←「最活跃」
//	2 常规
//	3 二课帖已截止（24 小时内）
//
// 为什么用 CASE 而不是把一个连续分数写进 ORDER BY：
// 分数随时间变化会让游标失效（翻页时前面的行重新排上来，用户看到重复条目）。
// 离散层在两次请求之间稳定。
const layerExpr = `CASE
        WHEN pinned THEN 0
        WHEN source_type = 'secondclass_post' AND signup_end_at IS NOT NULL
             AND signup_end_at > $NOW AND signup_end_at <= $NOW + interval '20 minutes' THEN 1
        WHEN source_type = 'secondclass_post' AND signup_end_at IS NOT NULL
             AND signup_end_at <= $NOW THEN 3
        ELSE 2
    END`

// List 按 Query 取一页。
//
// 实现要点：
//   - 游标是四元组 (layer, feed_at, id)，与索引顺序一致；
//   - 多取一条判断 hasMore，比 COUNT(*) 便宜得多；
//   - 搜索与筛选同时存在时**先筛选后搜索**，让索引先缩小集合；
//   - 无搜索时**排除过期二课帖**（推荐场景），有搜索时保留（检索场景）。
func (r *FeedPGRepo) List(ctx context.Context, q feed.Query, after feed.Cursor, limit int) ([]*feed.Item, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}

	var (
		conds []string
		args  []any
	)
	// 固定条件：未删 + 未过期。
	// 过期判定用**注入时钟**而不是 SQL 的 now()：
	// 后者取数据库服务器时间，与业务时钟可能不一致，测试也无法控制。
	now := r.nowFn()
	args = append(args, now)
	nowIdx := len(args)

	conds = append(conds, "deleted_at IS NULL")

	hasKeyword := strings.TrimSpace(q.Keyword) != ""

	// expires_at 过滤**只作用于推荐场景**（无搜索）。
	//
	// 为什么搜索时不加：expires_at 承载「这个内容还在不在有效期内」——
	// 活动办完了、通知过期了。但检索的语义是「找出历史上存在过的内容」，
	// 用户明确在搜某个词时，把已结束的都挡掉会让搜索
	// 「搜不到明明存在的东西」。
	//
	// 这个 bug 是拿 2018 年的真实活动数据测出来的：
	// 20 条全部 endTime 已过，于是搜索「篮球」返回 0 条，
	// 而库里明明躺着两条篮球赛。
	if !hasKeyword {
		conds = append(conds, fmt.Sprintf("(expires_at IS NULL OR expires_at > $%d)", nowIdx))
	}
	// 无搜索时：已截止超过 24 小时的二课帖不展示。
	//
	// 为什么有搜索时保留：无搜索是「推荐」（只给现在能用的），
	// 有搜索是「检索」（用户明确在找，可能是历史活动）。
	// 把历史内容藏起来会让搜索「搜不到明明存在的东西」。
	if !hasKeyword {
		conds = append(conds, fmt.Sprintf(`NOT (
            source_type = 'secondclass_post'
            AND signup_end_at IS NOT NULL
            AND signup_end_at < $%d - interval '24 hours'
        )`, nowIdx))
	}

	// 筛选：来源
	if q.Source != "" {
		args = append(args, string(q.Source))
		conds = append(conds, fmt.Sprintf("source_type = $%d", len(args)))
	}
	// 筛选：置顶三态
	if q.Pinned != nil {
		args = append(args, *q.Pinned)
		conds = append(conds, fmt.Sprintf("pinned = $%d", len(args)))
	}
	// 筛选：时间范围
	if !q.From.IsZero() {
		args = append(args, q.From)
		conds = append(conds, fmt.Sprintf("feed_at >= $%d", len(args)))
	}
	if !q.To.IsZero() {
		args = append(args, q.To)
		conds = append(conds, fmt.Sprintf("feed_at <= $%d", len(args)))
	}
	// 搜索：中文无分词器，用子串匹配；pg_trgm 可用时能走 GIN 索引
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		args = append(args, "%"+escapeLike(kw)+"%")
		conds = append(conds, fmt.Sprintf("search_text ILIKE $%d", len(args)))
	}

	// 游标：四元组 (layer, feed_at, id) 严格排在 after 之后。
	//
	// 展开成显式 OR 而不是行值比较：混合方向（layer ASC, feed_at DESC）
	// 下行值比较会判错，展开后每项方向明确。
	//
	// 单独存到 cursorCond 而不是并进 conds：它引用了 layer 别名，
	// 而 layer 是外层 CTE 算出来的，不能出现在 base CTE 的 WHERE 里。
	var cursorCond string
	if !after.Zero() {
		args = append(args, after.Layer)
		l := len(args)
		args = append(args, after.FeedAt)
		t := len(args)
		args = append(args, after.ID)
		i := len(args)
		cursorCond = fmt.Sprintf(
			// layer 更小 = 更靠前，所以「在 after 之后」是 layer 更大；
			// 同层内 feed_at 更早、id 更小。
			"(layer > $%d OR (layer = $%d AND feed_at < $%d) OR (layer = $%d AND feed_at = $%d AND id < $%d))",
			l, l, t, l, t, i)
	}

	args = append(args, limit+1) // 多取一条判 hasMore
	limitIdx := len(args)

	// 两段 CTE：
	//   base   做所有不依赖 layer 的过滤（含搜索与「无搜索时排除过期二课帖」）
	//   ranked 在 base 之上算出 layer
	// 游标条件放在**最外层** WHERE，因为只有那里能引用 layer 别名。
	layerSQL := strings.ReplaceAll(layerExpr, "$NOW", fmt.Sprintf("$%d", nowIdx))

	outerWhere := "TRUE"
	if cursorCond != "" {
		outerWhere = cursorCond
	}

	query := fmt.Sprintf(`
WITH base AS (
    SELECT id, source_type, source_id, title, summary, cover_url,
           feed_at, pinned, expires_at, signup_end_at, search_text, payload,
           (source_type = 'ad') AS sponsored
    FROM feed_items
    WHERE %s
), ranked AS (
    SELECT *, (%s) AS layer FROM base
)
SELECT id, source_type, source_id, title, summary, cover_url,
       feed_at, pinned, expires_at, signup_end_at, search_text, payload, sponsored
FROM ranked
WHERE %s
ORDER BY layer ASC, feed_at DESC, id DESC
LIMIT $%d`, strings.Join(conds, " AND "), layerSQL, outerWhere, limitIdx)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("feed: 查询失败：%w", err)
	}
	defer rows.Close()

	var out []*feed.Item
	for rows.Next() {
		var it feed.Item
		var st string
		if err := rows.Scan(
			&it.ID, &st, &it.SourceID, &it.Title, &it.Summary, &it.CoverURL,
			&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SignupEndAt,
			&it.SearchText, &it.Payload,
			&it.Sponsored,
		); err != nil {
			return nil, false, fmt.Errorf("feed: 扫描行失败：%w", err)
		}
		it.SourceType = feed.SourceType(st)
		out = append(out, &it)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("feed: 遍历行失败：%w", err)
	}

	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit] // 丢掉探路的那条
	}
	return out, hasMore, nil
}

// FindByID 取单条（含软删）。
func (r *FeedPGRepo) FindByID(ctx context.Context, id int64) (*feed.Item, error) {
	const q = `
SELECT id, source_type, source_id, title, summary, cover_url,
       feed_at, pinned, expires_at, signup_end_at, search_text, payload,
       (source_type = 'ad') AS sponsored
FROM feed_items WHERE id = $1`

	var it feed.Item
	var st string
	err := r.pool.QueryRow(ctx, q, id).Scan(
		&it.ID, &st, &it.SourceID, &it.Title, &it.Summary, &it.CoverURL,
		&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SignupEndAt,
		&it.SearchText, &it.Payload,
		&it.Sponsored,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, feed.ErrNotFound
		}
		return nil, fmt.Errorf("feed: 查询单条失败：%w", err)
	}
	it.SourceType = feed.SourceType(st)
	return &it, nil
}

// FindBySource 按 (来源类型, 上游 id) 取单条。
//
// 详情补全用：先读已有条目再合并 payload，避免整体覆盖。
func (r *FeedPGRepo) FindBySource(ctx context.Context, st feed.SourceType, sourceID int64) (*feed.Item, error) {
	const q = `
SELECT id, source_type, source_id, title, summary, cover_url,
       feed_at, pinned, expires_at, signup_end_at, search_text, payload,
       (source_type = 'ad') AS sponsored
FROM feed_items WHERE source_type = $1 AND source_id = $2 AND deleted_at IS NULL`

	var it feed.Item
	var src string
	err := r.pool.QueryRow(ctx, q, string(st), sourceID).Scan(
		&it.ID, &src, &it.SourceID, &it.Title, &it.Summary, &it.CoverURL,
		&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SignupEndAt,
		&it.SearchText, &it.Payload,
		&it.Sponsored,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, feed.ErrNotFound
		}
		return nil, fmt.Errorf("feed: 按来源查询失败：%w", err)
	}
	it.SourceType = feed.SourceType(src)
	return &it, nil
}

// MarkDeleted 软删（幂等）。
func (r *FeedPGRepo) MarkDeleted(ctx context.Context, id int64, at time.Time) error {
	const q = `UPDATE feed_items SET deleted_at = $2 WHERE id = $1 AND deleted_at IS NULL`
	if _, err := r.pool.Exec(ctx, q, id, at); err != nil {
		return fmt.Errorf("feed: 软删失败：%w", err)
	}
	return nil
}

// DeleteBySource 按来源软删。
func (r *FeedPGRepo) DeleteBySource(ctx context.Context, st feed.SourceType, sourceID int64, at time.Time) error {
	const q = `
UPDATE feed_items SET deleted_at = $3
WHERE source_type = $1 AND source_id = $2 AND deleted_at IS NULL`
	if _, err := r.pool.Exec(ctx, q, string(st), sourceID, at); err != nil {
		return fmt.Errorf("feed: 按来源软删失败：%w", err)
	}
	return nil
}

// escapeLike 转义 LIKE 的通配符。
//
// 不转义的后果：用户搜 "50%" 会变成「以 50 开头」的通配模式，
// 搜 "_" 会匹配任意单字符——结果莫名其妙且用户无法理解。
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	s = strings.ReplaceAll(s, "_", `\_`)
	return s
}
