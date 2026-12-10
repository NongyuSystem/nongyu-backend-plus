-- 0027_content_ranking.sql：帖子与信息流的互动计数与热度分（供共用推荐排序）。
--
-- 热度公式与 internal/content/rank.go 逐字一致：
--   engagement = ln(1+clicks)*1 + ln(1+likes)*2 + ln(1+replies)*3 + ln(1+favorites)*4
--   hot_score  = (engagement + prior) / (greatest(age_hours, 0) + 2.0)^1.5
--
-- 不在查询 ORDER BY 里实时用 now() 算分（否则无法走索引且游标翻页抖动），
-- 而是落库 hot_score 并由后台定时任务每 10 分钟批量重算最近 30 天内容。

BEGIN;

-- ---------- posts ----------
ALTER TABLE posts
    ADD COLUMN IF NOT EXISTS click_count    INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS like_count     INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS favorite_count INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS reply_count    INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS hot_score      DOUBLE PRECISION NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_posts_board_hot
    ON posts (board, hot_score DESC, published_at DESC, id DESC)
    WHERE deleted_at IS NULL;

-- 一次性回填历史帖子互动计数并初始化 hot_score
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
WHERE p.deleted_at IS NULL;

UPDATE posts
SET hot_score = (
        ln(1 + GREATEST(click_count, 0)) * 1.0 +
        ln(1 + GREATEST(like_count, 0)) * 2.0 +
        ln(1 + GREATEST(reply_count, 0)) * 3.0 +
        ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
        1.0
    ) / power(GREATEST(EXTRACT(EPOCH FROM (now() - published_at)) / 3600.0, 0) + 2.0, 1.5)
WHERE deleted_at IS NULL;

-- ---------- feed_items ----------
ALTER TABLE feed_items
    ADD COLUMN IF NOT EXISTS click_count    INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS like_count     INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS favorite_count INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS reply_count    INTEGER          NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS hot_score      DOUBLE PRECISION NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_feed_hot_order
    ON feed_items (pinned DESC, hot_score DESC, feed_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_feed_source_hot_order
    ON feed_items (source_type, pinned DESC, hot_score DESC, feed_at DESC, id DESC)
    WHERE deleted_at IS NULL;

-- 回填来自 posts 的互动计数到 feed_items
UPDATE feed_items f
SET click_count    = p.click_count,
    like_count     = p.like_count,
    favorite_count = p.favorite_count,
    reply_count    = p.reply_count
FROM posts p
WHERE f.source_type = 'post'
  AND f.source_id = p.id
  AND f.deleted_at IS NULL;

-- 初始化所有未删 feed_items 的 hot_score（按来源先验：activity=1.2 / secondclass=1.2 / announcement=1.0 / post=0.9 / ad=0.2）
UPDATE feed_items
SET hot_score = (
        ln(1 + GREATEST(click_count, 0)) * 1.0 +
        ln(1 + GREATEST(like_count, 0)) * 2.0 +
        ln(1 + GREATEST(reply_count, 0)) * 3.0 +
        ln(1 + GREATEST(favorite_count, 0)) * 4.0 +
        CASE source_type
            WHEN 'activity'         THEN 1.2
            WHEN 'secondclass_post' THEN 1.2
            WHEN 'announcement'     THEN 1.0
            WHEN 'post'             THEN 0.9
            WHEN 'ad'               THEN 0.2
            ELSE 1.0
        END
    ) / power(GREATEST(EXTRACT(EPOCH FROM (now() - feed_at)) / 3600.0, 0) + 2.0, 1.5)
WHERE deleted_at IS NULL;

COMMIT;
