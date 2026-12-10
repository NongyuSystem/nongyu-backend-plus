package store

// 管理端核对的 PG 实现。
//
// ## 排序策略
//
// 「随机抽 + 人工确认」里的「随机」不是纯随机：
// 纯随机会让最可疑的条目混在几千条里，管理员可能永远抽不到。
//
// 实际排序是两段：
//  1. conflict_count > 0 的优先，按 conflict_count 降序
//     —— 被多人重复提交是最强的异常信号
//  2. 其余按 feed_at 降序
//     —— 新内容更可能还没被核对过，也更容易影响用户
//
// 这样管理员每次打开看到的是「最值得看的 10 条」，
// 而不是「随机 10 条」。

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
)

// ReviewPGRepo 是 feed.ReviewRepo 的 PG 实现。
type ReviewPGRepo struct {
	pool *pgxpool.Pool
}

// NewReviewPGRepo 构造核对仓储。
func NewReviewPGRepo(pool *pgxpool.Pool) *ReviewPGRepo {
	return &ReviewPGRepo{pool: pool}
}

// ListReviewCandidates 取待核对样本。
func (r *ReviewPGRepo) ListReviewCandidates(ctx context.Context, limit int) ([]*feed.Item, error) {
	if limit <= 0 {
		limit = 10
	}

	const q = `
SELECT id, source_type, source_id, title, summary, cover_url,
       feed_at, pinned, expires_at, signup_end_at, search_text, payload,
       coalesce(first_submitted_by, 0), coalesce(first_submitted_via, ''),
       conflict_count, review_status,
       coalesce(reviewed_by, 0), reviewed_at
FROM feed_items
WHERE review_status = 'pending'
  AND deleted_at IS NULL
ORDER BY
    CASE WHEN conflict_count > 0 THEN 0 ELSE 1 END,
    conflict_count DESC,
    feed_at DESC
LIMIT $1`

	rows, err := r.pool.Query(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("feed: 取待核对样本失败：%w", err)
	}
	defer rows.Close()

	out := make([]*feed.Item, 0, limit)
	for rows.Next() {
		var it feed.Item
		var st string
		var reviewedAt *time.Time
		if err := rows.Scan(
			&it.ID, &st, &it.SourceID, &it.Title, &it.Summary, &it.CoverURL,
			&it.FeedAt, &it.Pinned, &it.ExpiresAt, &it.SignupEndAt,
			&it.SearchText, &it.Payload,
			&it.FirstSubmittedBy, &it.FirstSubmittedVia,
			&it.ConflictCount, &it.ReviewStatus,
			&it.ReviewedBy, &reviewedAt,
		); err != nil {
			return nil, fmt.Errorf("feed: 扫描待核对项失败：%w", err)
		}
		it.SourceType = feed.SourceType(st)
		it.ReviewedAt = reviewedAt
		out = append(out, &it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("feed: 遍历待核对项失败：%w", err)
	}
	return out, nil
}

// SetReviewStatus 写核对结果。
//
// 只更新 review_status / reviewed_by / reviewed_at，
// **不动任何内容字段**：核对是「确认/标记」，不是「修改」。
// 管理员若要改内容，应走独立的编辑端点（当前没有，将来需要时再加）。
//
// 返回 feed.ErrNotFound 表示 id 不存在（含已软删）。
func (r *ReviewPGRepo) SetReviewStatus(ctx context.Context, id int64,
	status string, reviewedBy int64) error {

	const q = `
UPDATE feed_items
SET review_status = $2,
    reviewed_by   = $3,
    reviewed_at   = now()
WHERE id = $1 AND deleted_at IS NULL`

	tag, err := r.pool.Exec(ctx, q, id, status, reviewedBy)
	if err != nil {
		return fmt.Errorf("feed: 写核对结果失败：%w", err)
	}
	if tag.RowsAffected() == 0 {
		return feed.ErrNotFound
	}
	return nil
}

// 编译期断言。
var _ feed.ReviewRepo = (*ReviewPGRepo)(nil)
