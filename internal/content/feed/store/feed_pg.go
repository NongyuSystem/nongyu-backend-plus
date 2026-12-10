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
    feed_at, pinned, expires_at, search_text, payload,
    created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11)
ON CONFLICT (source_type, source_id) DO UPDATE SET
    title       = EXCLUDED.title,
    summary     = EXCLUDED.summary,
    cover_url   = EXCLUDED.cover_url,
    feed_at     = EXCLUDED.feed_at,
    pinned      = EXCLUDED.pinned,
    expires_at  = EXCLUDED.expires_at,
    search_text = EXCLUDED.search_text,
    payload     = EXCLUDED.payload,
    updated_at  = $11
    -- created_at 刻意不在 SET 列表里：它是「首次进入流」的锚点，
    -- 被同步刷新会让「这条内容什么时候上的流」永久失真。
RETURNING id`

	payload := it.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	now := r.nowFn()
	err := r.pool.QueryRow(ctx, q,
		string(it.SourceType), it.SourceID, it.Title, it.Summary, it.CoverURL,
		it.FeedAt, it.Pinned, it.ExpiresAt, it.SearchText, payload, now,
	).Scan(&it.ID)
	if err != nil {
		return fmt.Errorf("feed: upsert 失败：%w", err)
	}
	return nil
}

// List 按 Query 取一页。
//
// 实现要点：
//   - 游标条件写成三元组比较，与索引顺序一致，避免退化成全表扫；
//   - 多取一条判断 hasMore，比 COUNT(*) 便宜得多（后者要扫完整个结果集）；
//   - 搜索与筛选同时存在时**先筛选后搜索**，让索引先缩小集合。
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
	conds = append(conds, fmt.Sprintf("(expires_at IS NULL OR expires_at > $%d)", nowIdx))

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

	// 游标：三元组严格小于。
	//
	// 展开成人能看懂的等价形式而不是行值比较 (a,b,c) < ($1,$2,$3)：
	// 行值比较在 pinned 为 DESC、其余 DESC 的混合方向下会判错，
	// 展开后每项方向明确，也不会被优化器误解。
	if !after.Zero() {
		args = append(args, after.Pinned)
		p := len(args)
		args = append(args, after.FeedAt)
		t := len(args)
		args = append(args, after.ID)
		i := len(args)
		conds = append(conds, fmt.Sprintf(
			// pinned DESC 下的「更靠后」：pinned 更小，或 pinned 相等且时间更早，
			// 或三者都相等但 id 更小。
			"(pinned < $%d OR (pinned = $%d AND feed_at < $%d) OR (pinned = $%d AND feed_at = $%d AND id < $%d))",
			p, p, t, p, t, i))
	}

	args = append(args, limit+1) // 多取一条判 hasMore
	limitIdx := len(args)

	query := fmt.Sprintf(`
SELECT id, source_type, source_id, title, summary, cover_url,
       feed_at, pinned, expires_at, search_text, payload,
       (source_type = 'ad') AS sponsored
FROM feed_items
WHERE %s
ORDER BY pinned DESC, feed_at DESC, id DESC
LIMIT $%d`, strings.Join(conds, " AND "), limitIdx)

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
			&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SearchText, &it.Payload,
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
       feed_at, pinned, expires_at, search_text, payload,
       (source_type = 'ad') AS sponsored
FROM feed_items WHERE id = $1`

	var it feed.Item
	var st string
	err := r.pool.QueryRow(ctx, q, id).Scan(
		&it.ID, &st, &it.SourceID, &it.Title, &it.Summary, &it.CoverURL,
		&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SearchText, &it.Payload,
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
