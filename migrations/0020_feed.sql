-- 统一内容流（feed）
--
-- 背景：二课帖子、学校通知、农屿活动、用户帖子、广告共五种内容来源，
-- 客户端要一条混合时间线，且支持搜索 + 筛选 + 游标翻页（滑动窗口）。
--
-- ## 为什么用物化流表而不是实时 UNION
--
-- 实时 UNION 五个源每次翻页都要扫五张表、各带自己的排序键，
-- 既有 JOIN 成本、又没法为「混合排序」和「全文搜索」建一个统一索引。
-- 物化一张 feed_items 后：
--   - 排序只有一个索引 (pinned, feed_at, id)，翻页是纯索引扫描；
--   - 搜索与筛选都在这张表上做，不用为每个源各写一遍；
--   - 各源的字段差异塞进 payload JSONB，不动主表结构。
--
-- 代价是「源变了要同步到流」。同步策略见 internal/content/feed/sync.go：
-- 本库源（posts/announcements）在写路径上双写，外部源（二课）由客户端回灌。
--
-- ## 为什么 feed_at 是独立字段而不是复用 published_at
--
-- 各源的「该出现在流里什么位置」语义不同：
--   - 帖子/通知：发布时间
--   - 活动：开始时间（下月办的活动不该被昨天的帖子埋掉）
--   - 广告：投放排期
-- 强行统一成 published_at 会让活动和广告排错位置。feed_at 承载归一后的值，
-- 原始时间留在 payload 里。

BEGIN;

CREATE TABLE IF NOT EXISTS feed_items (
    id          BIGSERIAL   PRIMARY KEY,

    -- 来源类型闭集。新增来源时要同时改这里与 Go 侧的 sourceSpecs，
    -- 并有测试锁住两者一致（见 feed_source_test.go）。
    source_type TEXT        NOT NULL
                CHECK (source_type IN ('secondclass_post', 'announcement', 'activity', 'post', 'ad')),
    -- 该源在各自表里的主键。与 source_type 一起构成幂等键。
    source_id   BIGINT      NOT NULL,

    title       TEXT        NOT NULL,
    summary     TEXT        NOT NULL DEFAULT '',
    cover_url   TEXT        NOT NULL DEFAULT '',

    -- ★ 归一后的「流时间」，排序用。与 payload 里的原始时间可能不同。
    feed_at     TIMESTAMPTZ NOT NULL,

    -- 置顶：与 feed_at 一起构成三元组游标（复用 pagination.Cursor 的 Flag 维度）。
    pinned      BOOLEAN     NOT NULL DEFAULT FALSE,

    -- 过期时间：活动结束、广告投放结束。查询时过滤，**不做物理删除**——
    -- 用户可能从推送点进来，删掉会让链接变成死链。
    expires_at  TIMESTAMPTZ,

    -- 搜索用的可读文本（标题 + 摘要 + 正文摘录）。
    -- 单独一列而不是搜索时拼接：拼接无法建索引。
    search_text TEXT        NOT NULL DEFAULT '',

    -- 各源特有的字段（活动地点、广告计费方式等）。
    -- 用 JSONB 而不是加列：五种源的字段差异大，加列会让主表变成稀疏大宽表。
    payload     JSONB       NOT NULL DEFAULT '{}'::jsonb,

    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at  TIMESTAMPTZ,

    -- 幂等键：同一源的同一对象只应在流里存在一行。
    CONSTRAINT uq_feed_source UNIQUE (source_type, source_id)
);

-- 主查询索引：置顶优先 + 流时间倒序 + id 兜底。
--
-- 三元组的顺序与 SQL 的 ORDER BY 必须逐字对应，否则索引用不上：
--   ORDER BY pinned DESC, feed_at DESC, id DESC
-- 部分索引只覆盖未删行，比全表索引小得多。
CREATE INDEX IF NOT EXISTS idx_feed_order
    ON feed_items (pinned DESC, feed_at DESC, id DESC)
    WHERE deleted_at IS NULL;

-- 按来源筛选 + 同样的排序。
-- 筛选是高频操作（切 Tab），单独建带 source_type 前缀的索引。
CREATE INDEX IF NOT EXISTS idx_feed_source_order
    ON feed_items (source_type, pinned DESC, feed_at DESC, id DESC)
    WHERE deleted_at IS NULL;

-- 过期过滤：索引里**不能**写 expires_at > now()。
--
-- now() 是 STABLE 而非 IMMUTABLE，PG 不允许它出现在索引谓词里
-- （会报 42P17: 索引声明中函数必需标记为 IMMUTABLE）。
-- 这是实测踩到的：初版写成 expires_at > now() 直接建表失败。
--
-- 正确做法：索引只按「有 expires_at 的都可能过期」建，
-- 具体的过期判定留给查询时的 WHERE。索引仍能加速 (pinned, feed_at, id) 的扫描。
CREATE INDEX IF NOT EXISTS idx_feed_active_order
    ON feed_items (pinned DESC, feed_at DESC, id DESC)
    WHERE deleted_at IS NULL;

COMMIT;

-- 搜索索引单独一个事务：
-- pg_trgm 扩展可能没装（需要超级用户），装不上时整个迁移不该失败——
-- 搜索会退化为全表 ILIKE（慢但可用），而 feed 主功能不受影响。
--
-- 为什么用 pg_trgm 而不是 tsvector：
-- PG 没有内置中文分词器（zhparser 需额外扩展）。to_tsvector('simple') 对中文
-- 会按空白切分，整句当一个 token，搜「篮球」命中不了「周末篮球赛」。
-- pg_trgm 做的是三元组子串匹配，`ILIKE '%篮球%'` 能走 GIN 索引，
-- 这是中文短文本搜索在无分词器环境下最实用的方案。
BEGIN;

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_trgm;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'pg_trgm 不可用（%），全文搜索将退化为顺序扫描', SQLERRM;
END $$;

COMMIT;

DO $$
BEGIN
    CREATE INDEX IF NOT EXISTS idx_feed_search_trgm
        ON feed_items USING GIN (search_text gin_trgm_ops)
        WHERE deleted_at IS NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'trgm 索引创建失败（pg_trgm 未装？%），搜索退化为顺序扫描', SQLERRM;
END $$;
