-- 内容流 A 方案：二课帖的报名截止时间
--
-- 需求：报名截止前 20 分钟「最活跃」（排最前），之后衰减下沉；
-- 截止超过 24 小时的，无搜索时不展示。
--
-- ## 为什么把 signup_end_at 提升成独立列，而不是留在 payload JSONB 里
--
-- 判层与过滤都要拿它和 now 比较。在 JSONB 上比较必须先把字符串转成
-- timestamptz（payload->>'signupEndTime' 是 text），这一步既无法走索引，
-- 又会在每一行上做一次解析——整个查询会退化成顺序扫描。
-- 提升成真列后，分层表达式与过滤条件都能用普通索引。
--
-- ## 为什么现在不回填历史数据
--
-- payload 里存的是字符串，SQL 侧解析它不可靠（格式尚未固定）。
-- feed_items 是本期新建的表，历史数据为空，不需要回填。
-- 若将来要回填，应由 Go 侧的 ParseFlexibleTime 逐行处理，不要在 SQL 里猜格式。

ALTER TABLE feed_items
    ADD COLUMN IF NOT EXISTS signup_end_at timestamptz;

-- 只给二课帖建索引：其它来源该列恒为 NULL，索引它们纯属浪费。
CREATE INDEX IF NOT EXISTS idx_feed_signup_end
    ON feed_items (signup_end_at)
    WHERE source_type = 'secondclass_post';
