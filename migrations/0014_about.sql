-- 0014_about.sql：关于农屿域（版本历史 / 荣誉 / 开发人员 / 协议条款）。
--
-- 四张表，全部只由管理端写入、App 侧只读：
--   about_history      —— 版本历史条目（按大版本分组展示）
--   about_honors       —— 荣誉
--   about_contributors —— 开发人员（IOT 工作室 + 广大同学）
--   about_agreements   —— 用户协议与隐私条款
--
-- 四个刻意的取舍，改表前先读 internal/extras/about/contract.go 的包注释：
--   1. **不解析版本名**：大版本用显式列 major_title / major_sort 表达，
--      绝不从 version_name（如 0.0.65test）里正则抠数字——那种命名真实存在，
--      解析必错。分组是管理端的显式判断，不是程序推断。
--   2. **不做外键关联 app_releases**：历史条目可以早于发布域上线存在，
--      也可以是尚未上传安装包的版本。用外键会把「录一条历史」和「传一个包」
--      绑死，而这两件事在本仓实际是由不同人、不同时间做的。
--   3. **协议条款按 key 幂等**：条款改版是覆盖同一条（version 递增），
--      不是新增一条，这样客户端记在本地键上的用户选择不会因为改版丢失。
--   4. **图片只存 URL 不存字节**：头像/荣誉图标走对象存储或公网直链，
--      库只存地址（与帖子附件、皮肤包同一口径：库不放大对象字节）。

BEGIN;

-- ── 版本历史 ────────────────────────────────────────────────
CREATE TABLE IF NOT EXISTS about_history (
    id           BIGSERIAL   PRIMARY KEY,
    -- major_title 是大版本标题（如「v0.5 系列」），也是分组键。
    major_title  TEXT        NOT NULL,
    -- major_sort 是大版本之间的排序权重，越大越靠前（一般为大版本号的整数部分）。
    major_sort   INTEGER     NOT NULL DEFAULT 0,
    -- summary 是大版本的一段总述，同组多条时取第一条非空的。
    summary      TEXT        NOT NULL DEFAULT '',
    version_code BIGINT      NOT NULL DEFAULT 0 CHECK (version_code >= 0),
    version_name TEXT        NOT NULL,
    title        TEXT        NOT NULL DEFAULT '',
    -- notes 是更新说明逐条列表（JSON 数组），存 jsonb 而不是拼接文本：
    -- 客户端要按条渲染成列表，拼接文本会让客户端重新做一次解析。
    notes        JSONB       NOT NULL DEFAULT '[]'::jsonb,
    -- released_at 存文本而不是 timestamptz：历史里有「2025 年 3 月」这种
    -- 只精确到月的真实记录，强制成时间戳会逼录入者编一个具体日子。
    -- 组内展示顺序按 version_code（新版本在前），不按这个字段排。
    released_at  TEXT        NOT NULL DEFAULT '',
    -- sort_order 只在 version_code 相同时作为人工微调（同一次发版拆多条）。
    sort_order   INTEGER     NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 与 AboutPGRepo.HistoryItems 的 ORDER BY 一一对应，别单独改一处。
CREATE INDEX IF NOT EXISTS about_history_order_idx
    ON about_history (major_sort DESC, major_title ASC, version_code DESC, sort_order DESC);

-- ── 荣誉 ────────────────────────────────────────────────────
CREATE TABLE IF NOT EXISTS about_honors (
    id          BIGSERIAL   PRIMARY KEY,
    title       TEXT        NOT NULL,
    issuer      TEXT        NOT NULL DEFAULT '',
    -- level 是级别（校级 / 省级 / 国家级…），自由文本，不做枚举：
    -- 同一个奖项在不同年份的叫法会变，硬枚举只会逼录入者选个「最像的」。
    level       TEXT        NOT NULL DEFAULT '',
    received_on TEXT        NOT NULL DEFAULT '',
    description TEXT        NOT NULL DEFAULT '',
    icon_url    TEXT        NOT NULL DEFAULT '',
    sort_order  INTEGER     NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS about_honors_order_idx ON about_honors (sort_order ASC, id ASC);

-- ── 开发人员 ────────────────────────────────────────────────
CREATE TABLE IF NOT EXISTS about_contributors (
    id           BIGSERIAL   PRIMARY KEY,
    -- group_name 只应取「IOT工作室」或「广大同学」（契约常量）；
    -- 不在库里加 CHECK：分组是产品文案，改文案时不该要求一次迁移，
    -- 合法性由服务层 ValidateGroup 在执行时兜住。
    group_name   TEXT        NOT NULL,
    avatar_url   TEXT        NOT NULL DEFAULT '',
    name         TEXT        NOT NULL,
    -- role 是职位分类（前端 / 后端 / 测试 / 设计 / 内测），同样自由文本。
    role         TEXT        NOT NULL DEFAULT '',
    contribution TEXT        NOT NULL DEFAULT '',
    sort_order   INTEGER     NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS about_contributors_order_idx
    ON about_contributors (sort_order ASC, id ASC);

-- ── 协议条款 ────────────────────────────────────────────────
CREATE TABLE IF NOT EXISTS about_agreements (
    -- key 是稳定标识（小写字母/数字/连字符），客户端本地键就靠它。
    key        TEXT        PRIMARY KEY,
    title      TEXT        NOT NULL,
    -- kind 只有 required / optional：必需条款客户端必须默认同意且不可关闭。
    kind       TEXT        NOT NULL CHECK (kind IN ('required', 'optional')),
    content    TEXT        NOT NULL DEFAULT '',
    -- version 是条款版本：实质变化时递增，客户端据此让用户重新确认。
    version    TEXT        NOT NULL DEFAULT '1',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ── 种子：协议条款结构 ──────────────────────────────────────
-- 只种「结构」（谁必需、谁可选），正文由产品/法务确认后经管理端
-- PUT /admin/about/agreements/:key 覆盖，不在迁移里写死一版正文——
-- 迁移是不可回滚的，把一版没定稿的正文冻进去只会让后来者改的时候
-- 分不清「这是正式版本」还是「这是占位」。
INSERT INTO about_agreements (key, title, kind, content, version) VALUES
    ('privacy', '隐私政策', 'required',
     '本政策说明农屿在提供教务、课程与校园生活服务时收集、使用与保护个人信息的方式。', '1'),
    ('terms', '用户协议', 'required',
     '本协议是您与农屿项目之间就使用农屿服务达成的约定，请在使用前完整阅读。', '1'),
    ('analytics', '改进体验（统计与诊断）', 'optional',
     '允许农屿收集匿名的使用统计与崩溃诊断数据，用于改进功能稳定性。该项可随时关闭，关闭不影响任何已有功能的使用。', '1'),
    ('push', '消息通知', 'optional',
     '允许农屿向您发送公告、成绩更新与课程变动提醒。关闭后仅不再收到主动推送，站内消息仍可查看。', '1')
ON CONFLICT (key) DO NOTHING;

COMMIT;
