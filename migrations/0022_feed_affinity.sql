-- 用户内容偏好（画像）：按「来源类型」的亲和度
--
-- ## 为什么是「按来源类型的亲和度」而不是「逐条打分」
--
-- 逐条打分需要给每条内容算向量、做近邻检索，那是向量库的活（要引 ES / pgvector），
-- 不该进这个项目的依赖边界。按类型的亲和度只需要一张窄表 + 几个计数，
-- 但它已经能表达「这个人更看活动还是更看通知」——
-- 这正是推荐要用的最关键一维。
--
-- ## 为什么现在大部分列都是 0（重要）
--
-- 2026-12-10 核实过真实数据：track_event 里**0 条带 props**，
-- post_replies / post_reactions 都是 0。也就是说**没有任何点击/互动历史**。
-- 因此真正的行为亲和度现在算不出来，只能：
--   1. 把结构建好、把采集路径留好；
--   2. 用可验证的**冷启动信号**（学院/专业匹配 + 专业关键词）先跑通逻辑；
--   3. 行为列在采到数据后由定时任务填充，接口不变。
--
-- 这一点必须写进表结构注释里，否则半年后有人看到全 0 会以为是 bug。

BEGIN;

CREATE TABLE IF NOT EXISTS user_feed_affinity (
    user_id     BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,

    -- 内容来源类型。闭集与 feed.sourceSpecs 的 KeySet 一致。
    source_type TEXT   NOT NULL
                CHECK (source_type IN (
                    'secondclass_post', 'announcement', 'activity', 'post', 'ad'
                )),

    -- ── 行为信号（当前恒为 0，采到数据后由任务填充）──────────────
    --
    -- 衰减后的点击计数。用 REAL 而不是 INT：每次点击按时间衰减后是小数。
    -- 衰减规则见 internal/content/feed/affinity.go 的 decayFactor。
    click_score  REAL NOT NULL DEFAULT 0,
    -- 互动次数（点赞/评论/收藏），原始计数不衰减（用于观察长期偏好）。
    engage_count INT  NOT NULL DEFAULT 0,

    -- ── 冷启动信号（当前唯一真正有值的部分）─────────────────────
    --
    -- 学院/专业与内容标题的匹配次数（如「【计】」「计算机学院」）。
    major_match  INT  NOT NULL DEFAULT 0,

    -- ── 聚合元信息 ────────────────────────────────────────────
    --
    -- last_click_at 让衰减可以增量计算：不必每次扫全量事件。
    last_click_at TIMESTAMPTZ,
    -- computed_at 是最后一次重算的时刻，供排障判断数据是否陈旧。
    computed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (user_id, source_type)
);

-- 按亲和度排序取「这个人最偏好的类型」时用。
CREATE INDEX IF NOT EXISTS idx_feed_affinity_score
    ON user_feed_affinity (user_id, click_score DESC, major_match DESC);

COMMIT;

-- 内容关键词表：把「用户的专业」映射成可匹配的关键词。
--
-- 为什么单独一张表而不是硬编码在 Go 里：专业名与关键词的对应会随学校
-- 院系调整变化，放表里可以由运维补，不必发版。
BEGIN;

CREATE TABLE IF NOT EXISTS feed_major_keywords (
    id         BIGSERIAL PRIMARY KEY,
    -- 专业名（来自 user_profiles.major，精确匹配）。
    major      TEXT NOT NULL,
    -- 用于在内容标题/正文里匹配的关键词。
    keyword    TEXT NOT NULL,
    -- weight 允许不同关键词不同权重（如专业名本身比泛化词更准）。
    weight     REAL NOT NULL DEFAULT 1.0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_feed_major_keyword UNIQUE (major, keyword)
);

CREATE INDEX IF NOT EXISTS idx_feed_major_keywords_major
    ON feed_major_keywords (major);

COMMIT;
