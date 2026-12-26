-- 0049_my_interactions.sql：发起侧「我的互动」查询索引（2026-12-25）。
--
-- 两个新端点只查发起方自己的数据：
--   - GET /posts/me/reactions?type=like|favorite|all：我点赞/收藏过的帖子；
--   - GET /posts/me/comments：我发表的评论（含评论点赞数与 likedByMe）。
--
-- 三者都按 (时间 DESC, id DESC) 游标翻页，索引列序与 ORDER BY / 游标条件对齐，
-- 避免翻页时退化为全表扫描与排序。

BEGIN;

-- 我的点赞/收藏：按 user + 靶子类型 + 反应类型倒序取下一页。
-- 部分索引限定 target_type='post'（评论点赞由下面单独的索引覆盖）。
CREATE INDEX IF NOT EXISTS idx_post_reactions_user_created
    ON post_reactions (user_id, target_type, reaction, created_at DESC, id DESC)
    WHERE target_type = 'post';

-- 我的评论：按作者 + 发布时间倒序取下一页。
CREATE INDEX IF NOT EXISTS idx_post_replies_author_published
    ON post_replies (author_id, published_at DESC, id DESC)
    WHERE deleted_at IS NULL;

-- 评论的点赞计数与 likedByMe 判定（仅评论 like，排除收藏与帖子反应）。
CREATE INDEX IF NOT EXISTS idx_post_reactions_comment_like
    ON post_reactions (target_id, user_id)
    WHERE target_type = 'comment' AND reaction = 'like';

COMMIT;
