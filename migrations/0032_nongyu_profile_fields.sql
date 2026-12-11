-- 0032_nongyu_profile_fields.sql：农屿画像扩展（封面 / 称号 / 公开个人标签）。
--
-- 需求（2026-12-11 维护者）：把 GET /identity/me 拆成两个接口——
-- 「学校的我」返回学校档案，「农屿的我」返回封面/称号/昵称/userId/公开个人标签。
--
-- 昵称、QQ、头像已经在 user_profiles 里（见 0002 的「农屿扩展」分组）；
-- 缺少的是封面、称号、公开标签三项，本次补上。
--
-- ## 为什么还是放在 user_profiles 同一行
--
-- 这三项与昵称/头像同一性质：**只允许本人修改**，且都是「一个人一份」。
-- 另起一张 nongyu_profiles 表会带来「两表要一起写、一起读」的事务负担，
-- 而收益只是形式上的分组。
--
-- 反过来说，如果将来农屿画像要做成「可有多套形象切换」，
-- 那时才需要独立的一对多表——现在没有这个需求。

BEGIN;

-- 封面图 URL。
--
-- 存 URL 而不是图片本身：对象存储已有（platform.ObjectStore），
-- 二进制进库会让备份/迁移变重，且无法走 CDN。
ALTER TABLE user_profiles ADD COLUMN IF NOT EXISTS cover_url TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN user_profiles.cover_url IS
    '农屿个人主页封面图 URL。空串表示未设置（客户端显示默认封面）。';

-- 称号：一个用户一个称号，如「学霸」「活跃答主」。
--
-- 存文本而不是外键指向称号表：当前没有「后台定义称号 + 统计使用量」
-- 的需求，加一张表只会多一次 join。若将来要做官方称号体系，
-- 再把这一列迁成 badge_id 外键即可（届时需要一次数据迁移）。
ALTER TABLE user_profiles ADD COLUMN IF NOT EXISTS badge TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN user_profiles.badge IS
    '农屿用户称号（单个自由文本）。空串表示无称号。';

-- 公开个人标签：用户自填的自由文本，多个。
--
-- 用 TEXT[] 而不是逗号串或 jsonb：
--   - 逗号串无法存含逗号的标签，且查询要靠 LIKE '%x%' 误匹配；
--   - jsonb 能存结构但查询语法更绕；
--   - TEXT[] 支持 @> 包含查询与数组长度约束，语义最直接。
--
-- 这个仓在 announcements.audience_roles 已经用过 INTEGER[]，
-- 理由相同（见 0005 里那段注释）。
ALTER TABLE user_profiles ADD COLUMN IF NOT EXISTS public_tags TEXT[] NOT NULL DEFAULT '{}';

COMMENT ON COLUMN user_profiles.public_tags IS
    '农屿公开个人标签（用户自填，最多 10 个，每个 ≤ 16 字）。为空数组表示无标签。';

-- 标签数量与长度在应用层校验（见 internal/identity/user/validate.go），
-- 这里只加一个总长兜底：防止有人绕过接口直接写库塞进极大数组。
-- 用 CHECK 而不是触发器：一条表达式约束比触发器更轻、更可读。
ALTER TABLE user_profiles DROP CONSTRAINT IF EXISTS chk_public_tags_size;
ALTER TABLE user_profiles ADD CONSTRAINT chk_public_tags_size
    CHECK (array_length(public_tags, 1) IS NULL OR array_length(public_tags, 1) <= 10);

COMMIT;
