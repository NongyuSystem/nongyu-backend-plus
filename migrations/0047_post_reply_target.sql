-- 0047_post_reply_target.sql：记录「回复的对象」（被回复的用户）。
--
-- 需求（2026-12-22 维护者）：探索页帖子评论要保留「被回复者知道谁回复了他」，
-- 并为之后「记录我点赞的帖子/评论、我收藏的帖子、我浏览的帖子」做铺垫。
-- 多级评论的父评论关系已由 parent_reply_id（0044）记录，但「回复了谁」需要
-- 显式落库，否则将来「我的互动」查询要每次沿 parent_reply_id 回溯父评论作者。
--
-- ## 契约
-- - target_user_id = 被回复的父评论作者（parent_reply_id > 0 时）；
-- - 一级评论（parent_reply_id = 0 / NULL）没有「被回复的评论作者」，保持 NULL；
--   帖主收到的是「reply」通知，走帖子作者字段，不需要在这里重复记。
-- - 不建外键：评论只有软删、没有硬删路径，不存在悬空引用；与 0044 同一取向。
-- - 层级不设上限，本列只记直接父评论作者，便于「谁回复了我」的精确查询。

BEGIN;

ALTER TABLE post_replies
    ADD COLUMN IF NOT EXISTS target_user_id BIGINT;

-- 历史数据回填：多级评论取父评论作者；一级评论留 NULL。
UPDATE post_replies r
   SET target_user_id = (
       SELECT p.author_id FROM post_replies p WHERE p.id = r.parent_reply_id
   )
 WHERE r.parent_reply_id IS NOT NULL AND r.parent_reply_id > 0;

COMMENT ON COLUMN post_replies.target_user_id IS
    '被回复的父评论作者 id。NULL 表示一级评论（评论的是帖子本身，不针对某条评论）。';

CREATE INDEX IF NOT EXISTS idx_post_replies_target_user
    ON post_replies (target_user_id, published_at DESC)
    WHERE deleted_at IS NULL AND target_user_id IS NOT NULL;

COMMIT;
