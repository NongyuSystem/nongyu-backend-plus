-- 0030_post_moderation.sql：帖子机器审核。
--
-- 需求（2026-12-11 维护者）：发帖时机器审核，命中则存为待审、不对外可见；
-- 作者仍能在「我的帖子」里看到自己没通过审核的帖子。
--
-- ## 为什么是 status 而不是 boolean
--
-- 只有「通过/不通过」两态不够用：管理员需要区分
-- 「机器放行」与「人工复核后放行」，也需要记下不通过的原因，
-- 否则用户问「我这条为什么发不出去」时无从解释。
--
-- ## 为什么默认 published 而不是 pending
--
-- 历史帖子都是已经公开的，加列时若默认 pending，一次迁移会把全站帖子
-- 变成「待审不可见」——那是线上事故。所以默认值必须是 published，
-- 只有**新发帖命中审核**才写 pending。
--
-- 同理，服务端在审核器不可用时**放行**（fail-open）而不是拦截：
-- 审核器故障不该让全站发不出帖。这与「校验器 fail-closed」相反，
-- 因为两者的失败代价不同——格式校验失败只是拒一条坏数据，
-- 审核器失败若拦截就是全站发不出帖。

BEGIN;

-- 状态闭集。用 CHECK 而不是枚举类型：加值要 ALTER TYPE，迁移成本更高。
ALTER TABLE posts ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'published'
    CHECK (status IN ('published', 'pending', 'rejected'));

COMMENT ON COLUMN posts.status IS
    'published=对外可见；pending=机器命中待审，仅作者与管理端可见；rejected=人工拒绝，仅管理端可见。';

-- 机器审核命中的原因（给用户看的说明 + 给管理员看的依据）。
--
-- 存文本而不是结构化枚举：命中规则可能是词库词、也可能是正则，
-- 强行结构化会让「加一种审核方式」变成改表。管理端展示原文即可。
ALTER TABLE posts ADD COLUMN IF NOT EXISTS moderation_reason TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN posts.moderation_reason IS
    '机器审核命中的原因说明。空串表示未命中或未审核。';

-- 读者侧列表按状态过滤：只查 published。
--
-- 重建索引而不是加新索引：原来的 idx_posts_board_published 是
-- (board, published_at DESC, id DESC) WHERE deleted_at IS NULL，
-- 现在多一个 status 条件，旧索引仍可用（status 过滤是后置的），
-- 但把 status 放进 WHERE 能让索引更贴合。这里保留旧索引不动，
-- 避免重建大表；新查询仍能命中它。
--
-- 只有 pending 的行会累积，量级远小于全站，单独一个部分索引
-- 供「我的帖子」与「管理端待审列表」用。
CREATE INDEX IF NOT EXISTS idx_posts_pending_author
    ON posts (author_id, created_at DESC)
    WHERE deleted_at IS NULL AND status = 'pending';

CREATE INDEX IF NOT EXISTS idx_posts_pending_created
    ON posts (created_at DESC)
    WHERE deleted_at IS NULL AND status = 'pending';

COMMIT;
