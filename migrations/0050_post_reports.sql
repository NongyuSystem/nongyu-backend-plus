-- 0050_post_reports.sql：用户举报（帖子 / 评论）落库（2026-12-30）。
--
-- 需求（2026-12-30 维护者）：用户举报功能包含对帖子的举报和对评论的举报，
-- 分别由两个会话端点受理；被举报者接收站内通知（不暴露举报人身份）。
--
-- ## 契约
-- - target_type ∈ ('post','comment')；target_id 指向 posts.id / post_replies.id；
-- - post_id 冗余保存所属帖子 id（举报帖子时即帖子 id），便于后续管理端按帖聚合；
-- - 同一举报人对同一靶子只允许一条举报（唯一约束），重复提交按幂等成功处理，
--   且不重复触发通知，避免骚扰被举报者；
-- - 不建外键：帖子 / 评论均走软删，举报记录需要保留至审核处理完成；
-- - reporter_id / 举报理由与补充说明只给服务端与后续管理端使用，绝不下发给被举报者。

BEGIN;

CREATE TABLE IF NOT EXISTS post_reports (
    id          BIGSERIAL PRIMARY KEY,
    target_type TEXT        NOT NULL CHECK (target_type IN ('post', 'comment')),
    target_id   BIGINT      NOT NULL,
    post_id     BIGINT      NOT NULL,
    reporter_id BIGINT      NOT NULL,
    reason      TEXT        NOT NULL,
    note        TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_post_reports_target_reporter UNIQUE (target_type, target_id, reporter_id)
);

COMMENT ON TABLE post_reports IS
    '用户举报记录（帖子/评论）。reporter_id、reason、note 不对外下发，供后续管理端审核使用。';

-- 管理端后续按靶子查看举报（同一靶子的多次举报按时间倒序）。
CREATE INDEX IF NOT EXISTS idx_post_reports_target
    ON post_reports (target_type, target_id, created_at DESC);

-- 管理端后续按时间浏览全部举报。
CREATE INDEX IF NOT EXISTS idx_post_reports_created
    ON post_reports (created_at DESC, id DESC);

COMMIT;
