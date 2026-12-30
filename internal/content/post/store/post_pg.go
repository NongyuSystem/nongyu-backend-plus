package store

// 帖子域的 PostgreSQL 仓储。
//
// 与 PostMemoryRepo 同一接口（post.Repo），同一排序与游标判据；区别只在于
// 「唯一性由谁保证」：
//   - 内存版靠 map 键 + 互斥锁；
//   - 本实现靠 post_reactions 的复合唯一索引 uq_post_reactions_target_user。
//
// 这不是实现细节的差异，而是**正确性归属**的差异：进程内锁在多副本部署下
// 等于没有，数据库唯一索引才是真正的闸门。所以 AddReaction 走
// INSERT ... ON CONFLICT DO NOTHING RETURNING id，由「有没有返回行」判定
// created，绝不先 SELECT 再 INSERT（那是竞态）。

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"fmt"
	"strings"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/content/post"
)

// PostPGRepo 是 post.Repo 的 PostgreSQL 实现。
//
// 本类型只做持久化：归属判定、编辑窗口、附件 key 校验都在服务层，
// 与内存实现的分工完全一致。
type PostPGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// NewPostPGRepo 构造 PG 仓储。nowFn 可为 nil（默认 time.Now）。
//
// 保留 nowFn 不是为了「让测试可注入时钟」这么泛的理由，而是为了让
// Create/CreateReply/MarkDeleted 写进库的时间戳与内存实现取同一个时钟源——
// 装配层把 Clock 传进来，两条路径的时间语义才不会漂移。
func NewPostPGRepo(pool *pgxpool.Pool, now func() time.Time) *PostPGRepo {
	if now == nil {
		now = time.Now
	}
	return &PostPGRepo{pool: pool, nowFn: now}
}

// postColumns 是 posts 表读出映射到 post.Post 的列序。
//
// 抽成常量而不是每处手写：列序与 scanPost 的 Scan 参数必须严格对齐，
// 两处各写一份迟早会出现「多扫一列」这种只在运行时炸的错误。
const postColumns = `
	id, board, title, body, attachments, detail, published_at, edited_at,
	deleted_at, author_id, click_count, like_count, favorite_count, reply_count,
	hot_score, created_at, updated_at, anonymous, status, moderation_reason`

// Create 实现 post.Repo。ID / 时间戳由数据库回填后写回入参。
func (r *PostPGRepo) Create(ctx context.Context, p *post.Post) error {
	now := r.nowFn()
	publishedAt := p.PublishedAt
	if publishedAt.IsZero() {
		publishedAt = now
	}
	if p.HotScore == 0 {
		p.HotScore = content.HotScore(p.Metrics(), now.Sub(publishedAt), content.DefaultPostPrior)
	}
	// attachments 是 TEXT[]：nil 与空数组在语义上都是「没附件」，
	// 但 NOT NULL 列不接受 NULL，统一收敛成空切片。
	attachments := p.Attachments
	if attachments == nil {
		attachments = []string{}
	}
	// detail 是 NOT NULL JSONB：空对象而不是 NULL，与列默认值保持一致。
	detail, err := post.NormalizeDetailJSON(p.Detail)
	if err != nil {
		return err
	}

	err = r.pool.QueryRow(ctx, `
		INSERT INTO posts (board, title, body, attachments, detail, author_id,
		                   anonymous, status, moderation_reason,
		                   published_at, edited_at, click_count, like_count,
		                   favorite_count, reply_count, hot_score, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$17)
		RETURNING id, published_at, hot_score, created_at, updated_at`,
		string(p.Board), p.Title, p.Body, attachments, detail, p.AuthorID,
		p.Anonymous, statusOrDefault(p.Status), p.ModerationReason,
		publishedAt, p.EditedAt, p.ClickCount, p.LikeCount,
		p.FavoriteCount, p.ReplyCount, p.HotScore, now,
	).Scan(&p.ID, &p.PublishedAt, &p.HotScore, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return err
	}
	return nil
}

// Update 实现 post.Repo：只覆盖标题/正文/附件/EditedAt，并推进 UpdatedAt。
//
// 已软删的行视为不存在（返回 not_found）：软删之后再编辑是用户不可见的状态，
// 让它成功只会把「删掉的帖子还能改」这种怪现象埋进数据里。
// publishedAt 与 authorID 刻意不在 SET 里——改了会让排序键与归属漂移。
func (r *PostPGRepo) Update(ctx context.Context, p *post.Post) error {
	attachments := p.Attachments
	if attachments == nil {
		attachments = []string{}
	}
	detail, err := post.NormalizeDetailJSON(p.Detail)
	if err != nil {
		return err
	}
	now := r.nowFn()

	tag, err := r.pool.Exec(ctx, `
		UPDATE posts
		   SET title = $2, body = $3, attachments = $4, detail = $5::jsonb,
		       edited_at = $6, updated_at = $7
		 WHERE id = $1 AND deleted_at IS NULL`,
		p.ID, p.Title, p.Body, attachments, detail, p.EditedAt, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	p.UpdatedAt = now
	return nil
}

// FindByID 实现 post.Repo（含已软删行，供归属与编辑窗口判定）。
func (r *PostPGRepo) FindByID(ctx context.Context, id int64) (*post.Post, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+postColumns+` FROM posts WHERE id = $1`, id)
	p, err := scanPost(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// FindByAttachmentKey 实现 post.Repo：attachments 里含该 key 的未软删帖子。
//
// 用数组包含运算符（`@>`）而不是 `= ANY(attachments)`：配合 attachments 上的
// GIN 索引（migrations/0044）能走索引，附件下载是每张图片一次的高频读。
func (r *PostPGRepo) FindByAttachmentKey(ctx context.Context, key string) ([]*post.Post, error) {
	if key == "" {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+postColumns+` FROM posts
		WHERE deleted_at IS NULL AND attachments @> ARRAY[$1::text]`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*post.Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// List 实现 post.Repo：按板块过滤（零值不过滤）+ publishedAt 倒序 + 游标分页。
func (r *PostPGRepo) List(ctx context.Context, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	// 读者侧只看已发布，board 为空也只是「不限板块」而不是「不限状态」。
	//
	// 这里**不能**在 board == "" 时转调 ListAll：ListAll 是管理端入口，
	// 不过滤状态——那样一传空 board 就会把待审帖漏给读者。
	return r.listPosts(ctx, after, limit, string(board), 0, true, "")
}

// ListAll 实现 post.Repo：跨板块（管理端）。
//
// status 为空表示不过滤（管理端要看全量）；非空时只看该状态，
// 用于「找出所有待审帖」这类工作流。
func (r *PostPGRepo) ListAll(ctx context.Context, after post.PageCursor, limit int, status string) ([]*post.Post, error) {
	// 管理端：要看到待审帖才能处理，所以 onlyPublished=false。
	return r.listPosts(ctx, after, limit, "", 0, false, status)
}

// ListHot 实现 post.Repo：按 hot_score DESC, published_at DESC, id DESC 分页，仅返回未软删行。
func (r *PostPGRepo) ListHot(ctx context.Context, board post.Board, after post.HotCursor, limit int) ([]*post.Post, error) {
	sql := `SELECT ` + postColumns + ` FROM posts
	         WHERE deleted_at IS NULL
	           AND status = 'published'
	           AND ($1 = '' OR board = $1)`
	args := []any{string(board)}

	if !after.Zero() {
		sql += `
	           AND (hot_score, published_at, id) < ($2, $3, $4)`
		args = append(args, after.HotScore, after.PublishedAt, after.ID)
	}
	sql += `
	         ORDER BY hot_score DESC, published_at DESC, id DESC`
	if limit > 0 {
		sql += `
	         LIMIT $` + strconv.Itoa(len(args)+1)
		args = append(args, limit)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*post.Post, 0)
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// IncrementClick 实现 post.Repo：未软删行 click_count+1 并重算 hot_score，返回更新后的行。
func (r *PostPGRepo) IncrementClick(ctx context.Context, id int64, now time.Time) (*post.Post, error) {
	if now.IsZero() {
		now = r.nowFn()
	}
	row := r.pool.QueryRow(ctx, `
		UPDATE posts
		   SET click_count = click_count + 1,
		       hot_score = (
		           ln(1 + GREATEST(click_count + 1, 0)) * 1.0 +
		           ln(1 + GREATEST(like_count, 0)) * 2.0 +
		           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
		           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
		           1.0
		       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
		 WHERE id = $1 AND deleted_at IS NULL
		 RETURNING `+postColumns, id, now)
	p, err := scanPost(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// RecomputeHotScores 实现 post.Repo：对账校准互动计数并重算窗口内未删帖的 hot_score。
func (r *PostPGRepo) RecomputeHotScores(ctx context.Context, now time.Time, window time.Duration) (int64, error) {
	if now.IsZero() {
		now = r.nowFn()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if window > 0 {
		cutoff := now.Add(-window)
		if _, err := tx.Exec(ctx, `
			UPDATE posts p
			   SET like_count = COALESCE((
			           SELECT COUNT(*) FROM post_reactions r
			            WHERE r.target_type = 'post' AND r.target_id = p.id AND r.reaction = 'like'
			       ), 0),
			       favorite_count = COALESCE((
			           SELECT COUNT(*) FROM post_reactions r
			            WHERE r.target_type = 'post' AND r.target_id = p.id AND r.reaction = 'favorite'
			       ), 0),
			       reply_count = COALESCE((
			           SELECT COUNT(*) FROM post_replies rp
			            WHERE rp.post_id = p.id AND rp.deleted_at IS NULL
			       ), 0)
			 WHERE p.deleted_at IS NULL AND p.published_at >= $1`, cutoff); err != nil {
			return 0, err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE posts
			   SET hot_score = (
			           ln(1 + GREATEST(click_count, 0)) * 1.0 +
			           ln(1 + GREATEST(like_count, 0)) * 2.0 +
			           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
			           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
			           1.0
			       ) / power(GREATEST(EXTRACT(EPOCH FROM ($1::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
			 WHERE deleted_at IS NULL AND published_at >= $2`, now, cutoff)
		if err != nil {
			return 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE posts p
		   SET like_count = COALESCE((
		           SELECT COUNT(*) FROM post_reactions r
		            WHERE r.target_type = 'post' AND r.target_id = p.id AND r.reaction = 'like'
		       ), 0),
		       favorite_count = COALESCE((
		           SELECT COUNT(*) FROM post_reactions r
		            WHERE r.target_type = 'post' AND r.target_id = p.id AND r.reaction = 'favorite'
		       ), 0),
		       reply_count = COALESCE((
		           SELECT COUNT(*) FROM post_replies rp
		            WHERE rp.post_id = p.id AND rp.deleted_at IS NULL
		       ), 0)
		 WHERE p.deleted_at IS NULL`); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE posts
		   SET hot_score = (
		           ln(1 + GREATEST(click_count, 0)) * 1.0 +
		           ln(1 + GREATEST(like_count, 0)) * 2.0 +
		           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
		           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
		           1.0
		       ) / power(GREATEST(EXTRACT(EPOCH FROM ($1::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
		 WHERE deleted_at IS NULL`, now)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ListByDetail 实现 post.Repo（按 detail 字段精确匹配）。
//
// 用 JSONB 包含运算符 `@>` 而不是 `detail->>'k' = v`：
//   - `@>` 能命中 GIN 索引 (idx_posts_detail_gin)，`->>` 不能；
//   - `@>` 的语义就是「JSON 里包含这些键值对」，与我们的 AND 语义一致。
//
// 但 `@>` 是**大小写敏感**的，而内存版用 EqualFold。为了让两套实现行为
// 一致，这里对每个条件同时接受原值与全小写值两种写法——
// 见 lowerVariants：`C语言` 会同时匹配 `C语言` 与 `c语言`。
// 这是「索引友好」与「大小写不敏感」之间的折中：不建表达式索引（
// 那要改表结构），而是让查询侧多给几个候选值。
func (r *PostPGRepo) ListByDetail(ctx context.Context, board post.Board, match map[string]string, after post.PageCursor, limit int) ([]*post.Post, error) {
	if len(match) == 0 {
		// 没有任何条件时不返回全表：那等于绕过了这个接口的存在理由
		//（它是「按字段查」，不是「列全部」）。
		return []*post.Post{}, nil
	}

	// 构造 OR 的多个 @> 条件：每个条件一组「原值 + 小写值」。
	// 例如 match={teacherName:"王老师"} → $(detail @> '{"teacherName":"王老师"}' OR detail @> '{"teacherName":"王老师"}')
	args := []any{string(board)}
	var conds []string
	idx := 2
	for k, v := range match {
		var ors []string
		for _, variant := range lowerVariants(v) {
			obj, err := json.Marshal(map[string]string{k: variant})
			if err != nil {
				return nil, err
			}
			ors = append(ors, fmt.Sprintf("detail @> $%d::jsonb", idx))
			args = append(args, string(obj))
			idx++
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	}

	sql := `SELECT ` + postColumns + ` FROM posts
	         WHERE deleted_at IS NULL
	           AND ($1 = '' OR board = $1)
	           AND ` + strings.Join(conds, " AND ")
	if !after.Zero() {
		sql += fmt.Sprintf(`
	           AND (published_at, id) < ($%d, $%d)`, idx, idx+1)
		args = append(args, after.PublishedAt, after.ID)
		idx += 2
	}
	sql += `
	         ORDER BY published_at DESC, id DESC`
	if limit > 0 {
		sql += fmt.Sprintf(`
	         LIMIT $%d`, idx)
		args = append(args, limit)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*post.Post, 0)
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// lowerVariants 返回一个值的「原样」与「全小写」两种写法（去重）。
//
// 用途见 ListByDetail 的说明：`@>` 大小写敏感，而业务上要求不敏感，
// 于是查询侧同时给两个候选。对纯中文值两者相同，会自动去重成一条。
func lowerVariants(v string) []string {
	v = strings.TrimSpace(v)
	lower := strings.ToLower(v)
	if lower == v {
		return []string{v}
	}
	return []string{v, lower}
}

// ListByAuthor 实现 post.Repo（「我的帖子」）。
//
// authorID <= 0 时**返回空列表而不是回落到全站**：这是隐私边界，
// 宁可返回空，也不要因为一次脏参数把所有人的帖子露出去。
func (r *PostPGRepo) ListByAuthor(ctx context.Context, authorID int64, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	if authorID <= 0 {
		return []*post.Post{}, nil
	}
	// 「我的帖子」：作者要看得到自己没通过审核的帖（含待审与已拒）。
	// 这是需求里明确要求的——否则用户发完看不到，只会以为坏了。
	// 空 status：作者的列表不按审核状态筛（要看到全部自己的帖）。
	return r.listPosts(ctx, after, limit, string(board), authorID, false, "")
}

// ListPublicByAuthor 实现 post.Repo（别人的主页看他的公开帖）。
//
// 只取 published 且**非匿名**的：
//   - 待审/已拒不该被别人看到；
//   - 匿名帖对外不展示作者，不能出现在「某人的帖子」里——
//     否则用户主页就把匿名帖给「归到人头上」了。
func (r *PostPGRepo) ListPublicByAuthor(ctx context.Context, authorID int64, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	if authorID <= 0 {
		return []*post.Post{}, nil
	}
	return r.listPostsPublicByAuthor(ctx, after, limit, string(board), authorID)
}

// AuthorPublicStats 实现 post.Repo。
//
// 聚合该作者的 published 且非匿名帖；空作者返回零值（不是错误）。
func (r *PostPGRepo) AuthorPublicStats(ctx context.Context, authorID int64) (post.AuthorStats, error) {
	var s post.AuthorStats
	if authorID <= 0 {
		return s, nil
	}
	err := r.pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(sum(click_count), 0),
		       COALESCE(sum(like_count), 0), COALESCE(sum(favorite_count), 0)
		  FROM posts
		 WHERE author_id = $1
		   AND deleted_at IS NULL
		   AND status = 'published'
		   AND anonymous = FALSE`, authorID).
		Scan(&s.PostCount, &s.ClickCount, &s.LikeCount, &s.FavoriteCount)
	if err != nil {
		return post.AuthorStats{}, err
	}
	return s, nil
}

// listPostsPublicByAuthor 与 listPosts 同构，多一个 anonymous = false 条件。
//
// 单独写一份而不是给 listPosts 加参数：那个函数已有 4 个可选条件
// （board/authorID/onlyPublished/status），再加一个 anonymous 参数会让
// 调用点难以看出到底筛了什么——而这几个都是隐私条件，漏一个就是越权。
func (r *PostPGRepo) listPostsPublicByAuthor(ctx context.Context, after post.PageCursor, limit int, board string, authorID int64) ([]*post.Post, error) {
	sql := `SELECT ` + postColumns + ` FROM posts
	         WHERE deleted_at IS NULL
	           AND status = 'published'
	           AND anonymous = FALSE
	           AND ($1 = '' OR board = $1)
	           AND author_id = $2`
	args := []any{board, authorID}

	if !after.Zero() {
		sql += `
	           AND (published_at, id) < ($3, $4)`
		args = append(args, after.PublishedAt, after.ID)
	}
	sql += `
	         ORDER BY published_at DESC, id DESC`
	if limit > 0 {
		sql += `
	         LIMIT $` + strconv.Itoa(len(args)+1)
		args = append(args, limit)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*post.Post, 0)
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// listPosts 是 List / ListAll / ListByAuthor 的共用实现。
//
// 三个可选条件都用「参数恒在、条件恒写」的方式承载：
//   - $1 board：空串表示不过滤；
//   - $2 authorID：<=0 表示不过滤（ListByAuthor 已在入口挡住 <=0）；
//   - $3 onlyPublished：为真时只看 status='published'；
//   - $4 status：非空时只看该状态（管理端筛选待审用）。
//
// onlyPublished 的取值是**调用方语义**决定的，不是参数化的：
//   - 读者侧 List：true —— 待审帖不该出现在公开列表；
//   - 我的帖子 ListByAuthor：false —— 作者要看得到自己没通过审核的帖；
//   - 管理端 ListAll：false —— 管理员要能看到待审帖才能处理。
//
// 这样把「谁能看到待审帖」写成调用点的常量，而不是让调用方传一个
// 可能传错的布尔参数——传错就是越权，且很难在 review 时发现。
//
// status 与 onlyPublished 同时给时按 AND 生效（两个条件都写进 WHERE），
// 但实际调用不会这么传：onlyPublished 是读者侧，status 是管理端。
func (r *PostPGRepo) listPosts(ctx context.Context, after post.PageCursor, limit int, board string, authorID int64, onlyPublished bool, status string) ([]*post.Post, error) {
	sql := `SELECT ` + postColumns + ` FROM posts
	         WHERE deleted_at IS NULL
	           AND ($1 = '' OR board = $1)
	           AND ($2 <= 0 OR author_id = $2)
	           AND (NOT $3 OR status = 'published')
	           AND ($4 = '' OR status = $4)`
	args := []any{board, authorID, onlyPublished, status}

	if !after.Zero() {
		// $5/$6 是游标（两个值）。
		sql += `
	           AND (published_at, id) < ($5, $6)`
		args = append(args, after.PublishedAt, after.ID)
	}
	sql += `
	         ORDER BY published_at DESC, id DESC`
	if limit > 0 {
		// LIMIT 的序号 = 已有参数个数 + 1；拼的只是 `$N` 这个数字，
		// 值一律走参数绑定。
		sql += `
	         LIMIT $` + strconv.Itoa(len(args)+1)
		args = append(args, limit)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*post.Post, 0)
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkDeleted 实现 post.Repo（幂等：已删或不存在都不报错以外的副作用）。
//
// 与内存实现对齐：目标行不存在 → not_found；已软删 → no-op 成功。
func (r *PostPGRepo) MarkDeleted(ctx context.Context, id int64, at time.Time) error {
	var exists bool
	err := r.pool.QueryRow(ctx, `SELECT true FROM posts WHERE id = $1`, id).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `
		UPDATE posts SET deleted_at = $2, updated_at = $2
		 WHERE id = $1 AND deleted_at IS NULL`, id, at)
	return err
}

// SetStatus 实现 post.Repo：修改审核状态。
//
// 只改 status 与 updated_at，不动 published_at——放行一条待审帖时，
// 它的「发布时间」应该是作者当初发的那一刻，不是管理员点通过的时刻。
// 改 published_at 会让帖子在列表里突然跳到最前面，那是错的行为。
// SetStatus 实现 post.Repo：修改审核状态。
//
// 只改 status 与 updated_at，不动 published_at——放行一条待审帖时，
// 它的「发布时间」应该是作者当初发的那一刻，不是管理员点通过的时刻。
// 改 published_at 会让帖子在列表里突然跳到最前面，那是错的行为。
//
// reason 空串表示不改原因（见 repo 接口的说明）：用 NULLIF 把空串转成
// NULL，再 COALESCE 回原值，一条 SQL 完成「非空才覆盖」。
func (r *PostPGRepo) SetStatus(ctx context.Context, id int64, status, reason string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE posts SET status = $2, updated_at = now(),
		       moderation_reason = COALESCE(NULLIF($3, ''), moderation_reason)
		 WHERE id = $1 AND deleted_at IS NULL`, id, status, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// 不存在或已软删：两种情况对管理端都是「这条不能操作了」。
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在或已删除")
	}
	return nil
}

// CreateReply 实现 post.Repo（同事务递增 posts.reply_count 并重算 hot_score）。
func (r *PostPGRepo) CreateReply(ctx context.Context, rp *post.Reply) error {
	now := r.nowFn()
	publishedAt := rp.PublishedAt
	if publishedAt.IsZero() {
		publishedAt = now
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// parent_reply_id 用 NULL 表示一级评论（领域里用 0 表达）。
	var parentID any
	if rp.ParentReplyID > 0 {
		parentID = rp.ParentReplyID
	}
	// target_user_id 用 NULL 表示一级评论（没有「被回复的评论作者」）。
	var targetUserID any
	if rp.TargetUserID > 0 {
		targetUserID = rp.TargetUserID
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO post_replies (post_id, body, author_id, parent_reply_id, target_user_id, published_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING id, published_at`,
		rp.PostID, rp.Body, rp.AuthorID, parentID, targetUserID, publishedAt,
	).Scan(&rp.ID, &rp.PublishedAt)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE posts
		   SET reply_count = reply_count + 1,
		       hot_score = (
		           ln(1 + GREATEST(click_count, 0)) * 1.0 +
		           ln(1 + GREATEST(like_count, 0)) * 2.0 +
		           ln(1 + GREATEST(reply_count + 1, 0)) * 3.0 +
		           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
		           1.0
		       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
		 WHERE id = $1 AND deleted_at IS NULL`, rp.PostID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListReplies 实现 post.Repo：publishedAt 升序、同刻 ID 升序（先来先看）。
func (r *PostPGRepo) ListReplies(ctx context.Context, postID int64, limit int) ([]*post.Reply, error) {
	sql := `
		SELECT id, post_id, body, author_id, COALESCE(parent_reply_id, 0),
		       COALESCE(target_user_id, 0), published_at, deleted_at
		  FROM post_replies
		 WHERE post_id = $1 AND deleted_at IS NULL
		 ORDER BY published_at ASC, id ASC`
	args := []any{postID}
	if limit > 0 {
		sql += ` LIMIT $2`
		args = append(args, limit)
	}

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*post.Reply, 0)
	for rows.Next() {
		var rp post.Reply
		if err := rows.Scan(&rp.ID, &rp.PostID, &rp.Body, &rp.AuthorID,
			&rp.ParentReplyID, &rp.TargetUserID, &rp.PublishedAt, &rp.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, &rp)
	}
	return out, rows.Err()
}

// FindReplyByID 实现 post.Repo（含已软删行）。
func (r *PostPGRepo) FindReplyByID(ctx context.Context, id int64) (*post.Reply, error) {
	var rp post.Reply
	err := r.pool.QueryRow(ctx, `
		SELECT id, post_id, body, author_id, COALESCE(parent_reply_id, 0),
		       COALESCE(target_user_id, 0), published_at, deleted_at
		  FROM post_replies WHERE id = $1`, id,
	).Scan(&rp.ID, &rp.PostID, &rp.Body, &rp.AuthorID, &rp.ParentReplyID,
		&rp.TargetUserID, &rp.PublishedAt, &rp.DeletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "留言不存在")
	}
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// MarkReplyDeleted 实现 post.Repo（幂等软删，实际删除时同事务递减 posts.reply_count 并重算 hot_score）。
//
// `WHERE deleted_at IS NULL` 让重复删除不改动任何行，
// 也不会把原本的删除时间覆盖成当前时间（审计价值）。
func (r *PostPGRepo) MarkReplyDeleted(ctx context.Context, id int64, at time.Time) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var postID int64
	err = tx.QueryRow(ctx, `
		UPDATE post_replies SET deleted_at = $2
		 WHERE id = $1 AND deleted_at IS NULL
		 RETURNING post_id`, id, at).Scan(&postID)
	if errors.Is(err, pgx.ErrNoRows) {
		// 区分「不存在」与「已删」：已删按幂等成功处理。
		var exists bool
		if qerr := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM post_replies WHERE id = $1)`, id).Scan(&exists); qerr != nil {
			return qerr
		}
		if !exists {
			return apperr.Errorf(apperr.CodeNotFound, "留言不存在")
		}
		return nil
	}
	if err != nil {
		return err
	}
	now := at
	if now.IsZero() {
		now = r.nowFn()
	}
	if _, err := tx.Exec(ctx, `
		UPDATE posts
		   SET reply_count = GREATEST(reply_count - 1, 0),
		       hot_score = (
		           ln(1 + GREATEST(click_count, 0)) * 1.0 +
		           ln(1 + GREATEST(like_count, 0)) * 2.0 +
		           ln(1 + GREATEST(reply_count - 1, 0)) * 3.0 +
		           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
		           1.0
		       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
		 WHERE id = $1 AND deleted_at IS NULL`, postID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// MarkRepliesDeletedByPost 实现 post.Repo（级联软删某帖下全部未删留言）。
//
// 一条 UPDATE 原子完成，避免逐条删的 N+1 与半状态。
func (r *PostPGRepo) MarkRepliesDeletedByPost(ctx context.Context, postID int64, at time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE post_replies SET deleted_at = $2
		 WHERE post_id = $1 AND deleted_at IS NULL`, postID, at)
	return err
}

// AddReaction 实现 post.Repo：同键已存在返回 created=false。
//
// 关键点：**唯一性判定交给数据库**。
//
//		INSERT ... ON CONFLICT DO NOTHING RETURNING id
//
//	  - 插入成功 → 有返回行 → created=true；
//	  - 键已存在 → ON CONFLICT 吞掉、无返回行 → pgx.ErrNoRows → created=false。
//
// 这里不能写成「先 SELECT 判断再 INSERT」：两个并发请求会同时看到「不存在」，
// 然后一个成功一个撞唯一索引报错——要么把 23505 当业务错误（脏），
// 要么重试（慢且仍可能失败）。ON CONFLICT DO NOTHING + RETURNING 是原子的，
// 且不需要把冲突错误转译成业务语义。
func (r *PostPGRepo) AddReaction(ctx context.Context, rn *post.Reaction) (bool, error) {
	now := r.nowFn()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO post_reactions (target_type, target_id, reaction, user_id, anonymous, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (target_type, target_id, reaction, user_id) DO NOTHING
		RETURNING id`,
		string(rn.TargetType), rn.TargetID, string(rn.Kind), rn.UserID, rn.Anonymous, now,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// 没有返回行 = 冲突被 DO NOTHING 吞掉 = 这条反应本来就在。
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rn.ID = id
	rn.CreatedAt = now
	if rn.TargetType == post.TargetPost {
		var updateSQL string
		switch rn.Kind {
		case post.ReactionLike:
			updateSQL = `
				UPDATE posts
				   SET like_count = like_count + 1,
				       hot_score = (
				           ln(1 + GREATEST(click_count, 0)) * 1.0 +
				           ln(1 + GREATEST(like_count + 1, 0)) * 2.0 +
				           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
				           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
				           1.0
				       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
				 WHERE id = $1 AND deleted_at IS NULL`
		case post.ReactionFavorite:
			updateSQL = `
				UPDATE posts
				   SET favorite_count = favorite_count + 1,
				       hot_score = (
				           ln(1 + GREATEST(click_count, 0)) * 1.0 +
				           ln(1 + GREATEST(like_count, 0)) * 2.0 +
				           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
				           ln(1 + GREATEST(favorite_count + 1, 0)) * 4.0 +
				           1.0
				       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
				 WHERE id = $1 AND deleted_at IS NULL`
		}
		if updateSQL != "" {
			if _, err := tx.Exec(ctx, updateSQL, rn.TargetID, now); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveReaction 实现 post.Repo（不存在时 removed=false，幂等）。
//
// 直接用 RowsAffected 判定，不先 SELECT：删除本身就是「存在性」的原子回答。
func (r *PostPGRepo) RemoveReaction(ctx context.Context, tt post.TargetType, targetID int64, rt post.ReactionKind, userID int64) (bool, error) {
	now := r.nowFn()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		DELETE FROM post_reactions
		 WHERE target_type = $1 AND target_id = $2 AND reaction = $3 AND user_id = $4`,
		string(tt), targetID, string(rt), userID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if tt == post.TargetPost {
		var updateSQL string
		switch rt {
		case post.ReactionLike:
			updateSQL = `
				UPDATE posts
				   SET like_count = GREATEST(like_count - 1, 0),
				       hot_score = (
				           ln(1 + GREATEST(click_count, 0)) * 1.0 +
				           ln(1 + GREATEST(like_count - 1, 0)) * 2.0 +
				           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
				           ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
				           1.0
				       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
				 WHERE id = $1 AND deleted_at IS NULL`
		case post.ReactionFavorite:
			updateSQL = `
				UPDATE posts
				   SET favorite_count = GREATEST(favorite_count - 1, 0),
				       hot_score = (
				           ln(1 + GREATEST(click_count, 0)) * 1.0 +
				           ln(1 + GREATEST(like_count, 0)) * 2.0 +
				           ln(1 + GREATEST(reply_count, 0)) * 3.0 +
				           ln(1 + GREATEST(favorite_count - 1, 0)) * 4.0 +
				           1.0
				       ) / power(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - published_at)) / 3600.0, 0) + 2.0, 1.5)
				 WHERE id = $1 AND deleted_at IS NULL`
		}
		if updateSQL != "" {
			if _, err := tx.Exec(ctx, updateSQL, targetID, now); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ReactionCounts 实现 post.Repo：一次查询同时取点赞数与收藏数。
//
// 用 COUNT(*) FILTER (WHERE ...) 而不是两条 SELECT：
// 两条查询会在写并发下给出**互相不一致**的快照（一条读到点赞前、一条读到之后），
// 界面上就会出现「likes+favorites 都对但总数不对」这种没法解释的现象。
// 单条聚合天然是同一个快照。
func (r *PostPGRepo) ReactionCounts(ctx context.Context, tt post.TargetType, targetID int64) (int, int, error) {
	var likes, favorites int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE reaction = $3),
		       COUNT(*) FILTER (WHERE reaction = $4)
		  FROM post_reactions
		 WHERE target_type = $1 AND target_id = $2`,
		string(tt), targetID, string(post.ReactionLike), string(post.ReactionFavorite),
	).Scan(&likes, &favorites)
	if err != nil {
		return 0, 0, err
	}
	return likes, favorites, nil
}

// HasReaction 实现 post.Repo。
func (r *PostPGRepo) HasReaction(ctx context.Context, tt post.TargetType, targetID int64, rt post.ReactionKind, userID int64) (bool, error) {
	var one int
	err := r.pool.QueryRow(ctx, `
		SELECT 1 FROM post_reactions
		 WHERE target_type = $1 AND target_id = $2 AND reaction = $3 AND user_id = $4
		 LIMIT 1`,
		string(tt), targetID, string(rt), userID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// postRowScanner 是 *pgx.Row 与 pgx.Rows 的公共读面，让 scanPost 两处复用。
//
// 本包内别的域各自有同形状的接口（announcement_pg.go 的 rowScanner）；
// 刻意不复用它们：域之间不该为了省三行代码而互相依赖私有符号，
// 那个符号一旦被改，坏的是另一个域的文件。
type postRowScanner interface {
	Scan(dest ...any) error
}

// scanPost 按 postColumns 的列序扫一行。attachments 落库是 TEXT[]。
func scanPost(s postRowScanner) (*post.Post, error) {
	var p post.Post
	var board string
	// detail 用 jsonb 列；pgx 能直接扫进 map[string]any，无需手工 Unmarshal。
	var detail []byte
	if err := s.Scan(&p.ID, &board, &p.Title, &p.Body, &p.Attachments, &detail,
		&p.PublishedAt, &p.EditedAt, &p.DeletedAt, &p.AuthorID,
		&p.ClickCount, &p.LikeCount, &p.FavoriteCount, &p.ReplyCount, &p.HotScore,
		&p.CreatedAt, &p.UpdatedAt, &p.Anonymous, &p.Status, &p.ModerationReason); err != nil {
		return nil, err
	}
	p.Board = post.Board(board)
	if p.Attachments == nil {
		p.Attachments = []string{}
	}
	if len(detail) > 0 {
		if err := json.Unmarshal(detail, &p.Detail); err != nil {
			return nil, err
		}
	}
	if p.Detail == nil {
		p.Detail = map[string]any{}
	}
	return &p, nil
}

// 编译期确认。
var _ post.Repo = (*PostPGRepo)(nil)

// ReceivedSummary 实现 post.Repo：统计当前作者未软删帖子的今日/累计获赞与被收藏，
// 并按 (user_id, anonymous) 聚合关注者列表（排除作者本人自赞/自藏）。
func (r *PostPGRepo) ReceivedSummary(ctx context.Context, authorID int64, todayStart time.Time, maxWatchers int) (post.ReceivedSummary, error) {
	var out post.ReceivedSummary
	err := r.pool.QueryRow(ctx, `
		SELECT
		    COALESCE(COUNT(*) FILTER (WHERE r.reaction = 'like'     AND r.created_at >= $2), 0),
		    COALESCE(COUNT(*) FILTER (WHERE r.reaction = 'favorite' AND r.created_at >= $2), 0),
		    COALESCE(COUNT(*) FILTER (WHERE r.reaction = 'like'), 0),
		    COALESCE(COUNT(*) FILTER (WHERE r.reaction = 'favorite'), 0)
		  FROM post_reactions r
		  JOIN posts p ON p.id = r.target_id
		 WHERE r.target_type = 'post'
		   AND p.author_id = $1
		   AND p.deleted_at IS NULL
		   AND r.user_id <> $1`,
		authorID, todayStart,
	).Scan(&out.TodayLikes, &out.TodayFavorites, &out.TotalLikes, &out.TotalFavorites)
	if err != nil {
		return post.ReceivedSummary{}, err
	}

	if maxWatchers <= 0 {
		maxWatchers = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT r.user_id, r.anonymous, COUNT(*) AS cnt, MAX(r.created_at) AS last_at
		  FROM post_reactions r
		  JOIN posts p ON p.id = r.target_id
		 WHERE r.target_type = 'post'
		   AND p.author_id = $1
		   AND p.deleted_at IS NULL
		   AND r.user_id <> $1
		 GROUP BY r.user_id, r.anonymous
		 ORDER BY cnt DESC, last_at DESC, r.user_id DESC
		 LIMIT $2`,
		authorID, maxWatchers,
	)
	if err != nil {
		return post.ReceivedSummary{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var w post.WatcherRow
		if err := rows.Scan(&w.UserID, &w.Anonymous, &w.InteractionCount, &w.LastInteractedAt); err != nil {
			return post.ReceivedSummary{}, err
		}
		out.Watchers = append(out.Watchers, w)
	}
	if err := rows.Err(); err != nil {
		return post.ReceivedSummary{}, err
	}
	return out, nil
}

// ListReceivedInteractions 实现 post.Repo：游标分页列出作者未软删帖子收到的他人点赞/收藏。
func (r *PostPGRepo) ListReceivedInteractions(ctx context.Context, authorID int64, kind post.ReactionKind, after post.InteractionCursor, limit int) ([]post.ReceivedInteractionRow, error) {
	args := []any{authorID}
	where := `r.target_type = 'post' AND p.author_id = $1 AND p.deleted_at IS NULL AND r.user_id <> $1`
	if kind != "" {
		args = append(args, string(kind))
		where += ` AND r.reaction = $` + strconv.Itoa(len(args))
	}
	if !after.Zero() {
		args = append(args, after.CreatedAt, after.ID)
		p1 := strconv.Itoa(len(args) - 1)
		p2 := strconv.Itoa(len(args))
		where += ` AND (r.created_at < $` + p1 + ` OR (r.created_at = $` + p1 + ` AND r.id < $` + p2 + `))`
	}
	args = append(args, limit)
	limitPos := strconv.Itoa(len(args))

	rows, err := r.pool.Query(ctx, `
		SELECT r.id, r.reaction, r.created_at, r.anonymous, r.user_id,
		       p.id, p.title, p.board, p.attachments
		  FROM post_reactions r
		  JOIN posts p ON p.id = r.target_id
		 WHERE `+where+`
		 ORDER BY r.created_at DESC, r.id DESC
		 LIMIT $`+limitPos,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []post.ReceivedInteractionRow
	for rows.Next() {
		var row post.ReceivedInteractionRow
		var reactStr, boardStr string
		if err := rows.Scan(
			&row.ID, &reactStr, &row.CreatedAt, &row.Anonymous, &row.ActorID,
			&row.PostID, &row.PostTitle, &boardStr, &row.PostAttachments,
		); err != nil {
			return nil, err
		}
		row.Kind = post.ReactionKind(reactStr)
		row.PostBoard = post.Board(boardStr)
		out = append(out, row)
	}
	return out, rows.Err()
}

// ListMyReactions 实现 post.Repo：按 (created_at DESC, id DESC) 列出我发起的帖子点赞/收藏。
// 包含自己的匿名反应；关联帖子软删时排除。
func (r *PostPGRepo) ListMyReactions(ctx context.Context, userID int64, kind post.ReactionKind, after post.InteractionCursor, limit int) ([]post.MyReactionRow, error) {
	args := []any{userID}
	where := `r.target_type = 'post' AND r.user_id = $1 AND p.deleted_at IS NULL`
	if kind != "" {
		args = append(args, string(kind))
		where += ` AND r.reaction = $` + strconv.Itoa(len(args))
	}
	if !after.Zero() {
		args = append(args, after.CreatedAt, after.ID)
		p1 := strconv.Itoa(len(args) - 1)
		p2 := strconv.Itoa(len(args))
		where += ` AND (r.created_at < $` + p1 + ` OR (r.created_at = $` + p1 + ` AND r.id < $` + p2 + `))`
	}
	args = append(args, limit)
	limitPos := strconv.Itoa(len(args))

	rows, err := r.pool.Query(ctx, `
		SELECT r.id, r.reaction, r.created_at,
		       p.id, p.title, p.board, p.attachments,
		       p.like_count, p.favorite_count, p.reply_count, p.click_count
		  FROM post_reactions r
		  JOIN posts p ON p.id = r.target_id
		 WHERE `+where+`
		 ORDER BY r.created_at DESC, r.id DESC
		 LIMIT $`+limitPos,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []post.MyReactionRow
	for rows.Next() {
		var row post.MyReactionRow
		var reactStr, boardStr string
		if err := rows.Scan(
			&row.ID, &reactStr, &row.CreatedAt,
			&row.Post.ID, &row.Post.Title, &boardStr, &row.Post.Attachments,
			&row.Post.LikeCount, &row.Post.FavoriteCount, &row.Post.ReplyCount, &row.Post.ClickCount,
		); err != nil {
			return nil, err
		}
		row.Kind = post.ReactionKind(reactStr)
		row.Post.Board = post.Board(boardStr)
		out = append(out, row)
	}
	return out, rows.Err()
}

// ListMyComments 实现 post.Repo：按 (published_at DESC, id DESC) 列出我发表且未软删的评论。
// 关联帖子软删时排除；评论点赞数与 likedByMe 用相关子查询现算。
func (r *PostPGRepo) ListMyComments(ctx context.Context, authorID int64, after post.InteractionCursor, limit int) ([]post.MyCommentRow, error) {
	args := []any{authorID}
	where := `rp.author_id = $1 AND rp.deleted_at IS NULL AND p.deleted_at IS NULL`
	if !after.Zero() {
		args = append(args, after.CreatedAt, after.ID)
		p1 := strconv.Itoa(len(args) - 1)
		p2 := strconv.Itoa(len(args))
		where += ` AND (rp.published_at < $` + p1 + ` OR (rp.published_at = $` + p1 + ` AND rp.id < $` + p2 + `))`
	}
	args = append(args, limit)
	limitPos := strconv.Itoa(len(args))

	rows, err := r.pool.Query(ctx, `
		SELECT rp.id, rp.post_id, COALESCE(rp.parent_reply_id, 0), rp.body, rp.published_at,
		       COALESCE((
		           SELECT COUNT(*) FROM post_reactions lr
		            WHERE lr.target_type = 'comment' AND lr.target_id = rp.id
		              AND lr.reaction = 'like'
		       ), 0) AS like_count,
		       EXISTS (
		           SELECT 1 FROM post_reactions lr
		            WHERE lr.target_type = 'comment' AND lr.target_id = rp.id
		              AND lr.reaction = 'like' AND lr.user_id = $1
		       ) AS liked_by_me,
		       p.id, p.title, p.board, p.attachments,
		       p.like_count, p.favorite_count, p.reply_count, p.click_count
		  FROM post_replies rp
		  JOIN posts p ON p.id = rp.post_id
		 WHERE `+where+`
		 ORDER BY rp.published_at DESC, rp.id DESC
		 LIMIT $`+limitPos,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []post.MyCommentRow
	for rows.Next() {
		var row post.MyCommentRow
		var boardStr string
		if err := rows.Scan(
			&row.ID, &row.PostID, &row.ParentReplyID, &row.Body, &row.PublishedAt,
			&row.LikeCount, &row.LikedByMe,
			&row.Post.ID, &row.Post.Title, &boardStr, &row.Post.Attachments,
			&row.Post.LikeCount, &row.Post.FavoriteCount, &row.Post.ReplyCount, &row.Post.ClickCount,
		); err != nil {
			return nil, err
		}
		row.Post.Board = post.Board(boardStr)
		out = append(out, row)
	}
	return out, rows.Err()
}

// AddReport 实现 post.Repo：记录一条用户举报。
// 依赖唯一约束 uq_post_reports_target_reporter 做幂等：同一举报人对同一靶子
// 重复提交时 ON CONFLICT DO NOTHING 拿不到 RETURNING 行，返回 created=false。
func (r *PostPGRepo) AddReport(ctx context.Context, rep *post.Report) (bool, error) {
	createdAt := rep.CreatedAt
	if createdAt.IsZero() {
		createdAt = r.nowFn()
	}
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO post_reports (target_type, target_id, post_id, reporter_id, reason, note, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (target_type, target_id, reporter_id) DO NOTHING
		RETURNING id`,
		string(rep.TargetType), rep.TargetID, rep.PostID, rep.ReporterID,
		rep.Reason, rep.Note, createdAt,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rep.ID = id
	rep.CreatedAt = createdAt
	return true, nil
}

// statusOrDefault 把空状态补成 published。
//
// 为什么需要：Status 是后加字段，既有代码路径（测试、导入脚本）可能不设它。
// 空串直接进库会撞 CHECK 约束，而「不设状态」的语义显然是「正常发布」。
func statusOrDefault(s string) string {
	if s == "" {
		return post.StatusPublished
	}
	return s
}
