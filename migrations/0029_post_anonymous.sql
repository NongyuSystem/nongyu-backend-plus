-- 0029_post_anonymous.sql：帖子支持匿名发布。
--
-- 需求（2026-12-11 维护者）：发帖时可选择匿名，普通用户看不到发布人。
--
-- ## 只加一列的原因
--
-- author_id 必须保留——匿名是「对外不展示」，不是「系统不知道是谁」：
--   - 管理端处理举报/违规时必须能查到真实作者（这也是本仓一贯的
--     「管理端可见、公共输出不可见」边界，与 id_card / 手机号同一处理）；
--   - 「我的帖子」列表要能列出自己发的匿名帖；
--   - 作者本人删除/编辑自己的帖子仍然需要作者身份校验。
--
-- 所以这里加的是「展示开关」，不是「把作者抹掉」。
--
-- ## 与隐私规则的关系
--
-- 见 internal/content/feed/privacy.go：公共输出里作者只能显示
-- nickname 或「用户<id>」占位。匿名帖更进一步——连 nickname 也不给，
-- 统一显示为「匿名用户」。
--
-- 注意 nickname 本身就是用户自设的展示名，不是真实姓名；
-- 所以匿名不是「合规要求」，而是「用户意愿」：不想让人把
-- 多个帖子关联到同一个人。
--
-- 默认 false：历史帖子全部是实名的，不需要回填。

BEGIN;

ALTER TABLE posts ADD COLUMN IF NOT EXISTS anonymous BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN posts.anonymous IS
    '匿名发布：对外不展示作者。author_id 仍保留，供管理端追溯与本人编辑/删除。';

COMMIT;
