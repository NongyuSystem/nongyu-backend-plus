-- 0031_moderation_words.sql：敏感词库表。
--
-- 需求（2026-12-11 维护者）：方案 B —— 词库存数据库，管理端可增删改，
-- 改词不用发版；匹配用前缀树（Trie/DFA）。
--
-- ## 为什么是表而不是 go:embed 常量
--
-- 敏感词的时效性很强：新的违规说法每周都在变。若编译进二进制，
-- 每次加词都要走「改代码 → CI → 构建镜像 → 部署」，
-- 而实际需要的是「管理员点一下加个词」。这正是 post_type_rule
-- 那套「数据驱动」思路的延续。
--
-- ## 为什么带 category
--
-- 词库要分级：色情/暴恐该拦，而政治类在校园社区会造成大量误判。
-- 带 category 才能「先只启用高置信类别」，也方便统计命中分布。
--
-- ## 为什么 enabled 是独立开关而不是删行
--
-- 误加的敏感词直接删会丢掉「这个词曾经被加过」的事实，
-- 出问题时（比如某个正常词被误拦）无法回溯。
-- 停用保留行，随时可恢复。

BEGIN;

CREATE TABLE IF NOT EXISTS moderation_words (
    id          BIGSERIAL   PRIMARY KEY,
    -- 词本身。规范化后（小写、去首尾空白）存，避免 "Apple" 与 "apple" 两条。
    word        TEXT        NOT NULL,
    -- 分类：porn / violence / weapon / ad / politics / gfw / other ...
    -- 不做 CHECK 闭集：分类会随词库来源扩展，锁死会让加分类变成改迁移。
    category    TEXT        NOT NULL DEFAULT 'other',
    -- 是否生效。停用不删行，便于回溯与恢复。
    enabled     BOOLEAN     NOT NULL DEFAULT TRUE,
    -- 来源说明（如「Sensitive-lexicon/色情词库.txt v2026-11」），
    -- 便于日后判断这个词是哪批导入的、要不要随上游更新。
    source      TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 同一个词只留一条。词是匹配单位，重复没有意义且会让 Trie 构建重复。
    CONSTRAINT uq_moderation_words_word UNIQUE (word)
);

-- 构建 Trie 时按 enabled 全量拉取，按 category 分组统计也要用。
CREATE INDEX IF NOT EXISTS idx_moderation_words_enabled
    ON moderation_words (category) WHERE enabled;

COMMENT ON TABLE moderation_words IS
    '敏感词库。发帖时用前缀树匹配，命中转待审（见 internal/content/post/moderation.go）。';

COMMIT;
