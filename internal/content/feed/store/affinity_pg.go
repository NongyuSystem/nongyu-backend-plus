// Package store 里 feed 的 PG 实现：画像部分。
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
)

// AffinityPGRepo 是 feed.AffinityRepo 的 PG 实现。
//
// **刻意与 FeedPGRepo 分开**：两个接口都有 Upsert 方法但签名不同
// （一个收 *Item、一个收 Affinity），塞进同一个 struct 会方法名冲突。
// 分开也更清楚：内容流的存储与用户画像的存储是两件事。
type AffinityPGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// 编译期断言。
var _ feed.AffinityRepo = (*AffinityPGRepo)(nil)

// NewAffinityPGRepo 构造画像仓储。now 可为 nil（默认 time.Now）。
func NewAffinityPGRepo(pool *pgxpool.Pool, now func() time.Time) *AffinityPGRepo {
	if now == nil {
		now = time.Now
	}
	return &AffinityPGRepo{pool: pool, nowFn: now}
}

// Get 取一条偏好；不存在返回 feed.ErrNotFound。
func (r *AffinityPGRepo) Get(ctx context.Context, userID int64, st feed.SourceType) (feed.Affinity, error) {
	const q = `
SELECT user_id, source_type, click_score, engage_count, major_match,
       last_click_at, computed_at
FROM user_feed_affinity
WHERE user_id = $1 AND source_type = $2`

	var a feed.Affinity
	var src string
	err := r.pool.QueryRow(ctx, q, userID, string(st)).Scan(
		&a.UserID, &src, &a.ClickScore, &a.EngageCount, &a.MajorMatch,
		&a.LastClickAt, &a.ComputedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return feed.Affinity{}, feed.ErrNotFound
		}
		return feed.Affinity{}, fmt.Errorf("feed: 读偏好失败：%w", err)
	}
	a.SourceType = feed.SourceType(src)
	return a, nil
}

// ListByUser 取一个用户的全部偏好，按 Score 降序。
//
// 排序在 SQL 里做（有 idx_feed_affinity_score 索引）：
// Score 是 click_score*1 + log1p(engage)*0.5 + log1p(major)*0.3，
// 但索引只能覆盖 click_score DESC, major_match DESC。
// 因此 SQL 先按索引顺序粗排，精确排序交给调用方（Go 侧复算 Score）。
// 这里返回的顺序是「近似有序」，Go 侧 ListAffinity 在内存里做精确排序——
// 类型只有 5 种，内存排序成本可忽略。
func (r *AffinityPGRepo) ListByUser(ctx context.Context, userID int64) ([]feed.Affinity, error) {
	const q = `
SELECT user_id, source_type, click_score, engage_count, major_match,
       last_click_at, computed_at
FROM user_feed_affinity
WHERE user_id = $1
ORDER BY click_score DESC, major_match DESC, source_type`

	rows, err := r.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("feed: 读偏好列表失败：%w", err)
	}
	defer rows.Close()

	var out []feed.Affinity
	for rows.Next() {
		var a feed.Affinity
		var src string
		if err := rows.Scan(
			&a.UserID, &src, &a.ClickScore, &a.EngageCount, &a.MajorMatch,
			&a.LastClickAt, &a.ComputedAt,
		); err != nil {
			return nil, fmt.Errorf("feed: 扫描偏好失败：%w", err)
		}
		a.SourceType = feed.SourceType(src)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("feed: 遍历偏好失败：%w", err)
	}
	return out, nil
}

// Upsert 写入/更新偏好。
//
// 冲突时更新三个信号列与元信息。**不更新 user_id / source_type**
// （它们是主键的一部分，本来就不会变）。
func (r *AffinityPGRepo) Upsert(ctx context.Context, a feed.Affinity) error {
	const q = `
INSERT INTO user_feed_affinity (
    user_id, source_type, click_score, engage_count, major_match,
    last_click_at, computed_at
) VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (user_id, source_type) DO UPDATE SET
    click_score   = EXCLUDED.click_score,
    engage_count  = EXCLUDED.engage_count,
    major_match   = EXCLUDED.major_match,
    last_click_at = EXCLUDED.last_click_at,
    computed_at   = EXCLUDED.computed_at`

	if _, err := r.pool.Exec(ctx, q,
		a.UserID, string(a.SourceType), a.ClickScore, a.EngageCount, a.MajorMatch,
		a.LastClickAt, a.ComputedAt,
	); err != nil {
		return fmt.Errorf("feed: 写偏好失败：%w", err)
	}
	return nil
}

// AddClick 原子累加点击分数。
//
// 用一条 SQL 的 ON CONFLICT DO UPDATE 做原子累加，
// 而不是「读-改-写」：并发点击会丢更新。
func (r *AffinityPGRepo) AddClick(ctx context.Context, userID int64, st feed.SourceType, at time.Time, amount float64) error {
	const q = `
INSERT INTO user_feed_affinity (user_id, source_type, click_score, last_click_at, computed_at)
VALUES ($1,$2,$3,$4,$4)
ON CONFLICT (user_id, source_type) DO UPDATE SET
    click_score   = user_feed_affinity.click_score + EXCLUDED.click_score,
    last_click_at = EXCLUDED.last_click_at,
    computed_at   = EXCLUDED.computed_at`

	if _, err := r.pool.Exec(ctx, q, userID, string(st), amount, at); err != nil {
		return fmt.Errorf("feed: 累加点击失败：%w", err)
	}
	return nil
}

// AddEngage 累加互动次数。
func (r *AffinityPGRepo) AddEngage(ctx context.Context, userID int64, st feed.SourceType) error {
	const q = `
INSERT INTO user_feed_affinity (user_id, source_type, engage_count, computed_at)
VALUES ($1,$2,1,$3)
ON CONFLICT (user_id, source_type) DO UPDATE SET
    engage_count = user_feed_affinity.engage_count + 1,
    computed_at  = EXCLUDED.computed_at`

	if _, err := r.pool.Exec(ctx, q, userID, string(st), r.nowFn()); err != nil {
		return fmt.Errorf("feed: 累加互动失败：%w", err)
	}
	return nil
}

// AddMajorMatch 累加专业匹配次数（可为负，用于重算时冲抵）。
func (r *AffinityPGRepo) AddMajorMatch(ctx context.Context, userID int64, st feed.SourceType, n int) error {
	const q = `
INSERT INTO user_feed_affinity (user_id, source_type, major_match, computed_at)
VALUES ($1,$2,$3,$4)
ON CONFLICT (user_id, source_type) DO UPDATE SET
    major_match = user_feed_affinity.major_match + EXCLUDED.major_match,
    computed_at = EXCLUDED.computed_at`

	if _, err := r.pool.Exec(ctx, q, userID, string(st), n, r.nowFn()); err != nil {
		return fmt.Errorf("feed: 累加专业匹配失败：%w", err)
	}
	return nil
}

// PGKeywordRepo 提供「专业 → 关键词」映射。
type PGKeywordRepo struct {
	pool *pgxpool.Pool
}

// NewPGKeywordRepo 构造关键词仓储。
func NewPGKeywordRepo(pool *pgxpool.Pool) *PGKeywordRepo {
	return &PGKeywordRepo{pool: pool}
}

// KeywordsForMajor 返回某专业的关键词集合。
func (r *PGKeywordRepo) KeywordsForMajor(ctx context.Context, major string) ([]feed.MajorKeyword, error) {
	const q = `
SELECT keyword, weight FROM feed_major_keywords
WHERE major = $1
ORDER BY weight DESC, keyword`

	rows, err := r.pool.Query(ctx, q, major)
	if err != nil {
		return nil, fmt.Errorf("feed: 读专业关键词失败：%w", err)
	}
	defer rows.Close()
	return scanKeywords(rows)
}

// AllMajorKeywords 返回全部专业的全部关键词（供批量预热）。
func (r *PGKeywordRepo) AllMajorKeywords(ctx context.Context) (map[string][]feed.MajorKeyword, error) {
	const q = `
SELECT major, keyword, weight FROM feed_major_keywords
ORDER BY major, weight DESC, keyword`

	rows, err := r.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("feed: 读关键词表失败：%w", err)
	}
	defer rows.Close()

	out := map[string][]feed.MajorKeyword{}
	for rows.Next() {
		var major string
		var k feed.MajorKeyword
		if err := rows.Scan(&major, &k.Keyword, &k.Weight); err != nil {
			return nil, fmt.Errorf("feed: 扫描关键词失败：%w", err)
		}
		out[major] = append(out[major], k)
	}
	return out, rows.Err()
}

// scanKeywords 把行扫成关键词切片。
func scanKeywords(rows pgx.Rows) ([]feed.MajorKeyword, error) {
	var out []feed.MajorKeyword
	for rows.Next() {
		var k feed.MajorKeyword
		if err := rows.Scan(&k.Keyword, &k.Weight); err != nil {
			return nil, fmt.Errorf("feed: 扫描关键词失败：%w", err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
