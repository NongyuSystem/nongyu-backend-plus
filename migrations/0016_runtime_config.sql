-- 0016_runtime_config.sql：运行时可变配置。
--
-- 只存**允许在线修改**的少数几项。绝大多数配置（密钥、连接串、出站白名单）
-- 仍来自环境变量并要求重启——把它们做成可热改只会放大风险面。
--
-- 设计要点：
--   1. 用 key/value 而不是一张宽表：加一项不用改表结构；
--   2. value 存 JSONB：数值、字符串、列表都能放，读取方自己解；
--   3. updated_by / updated_at 记录谁在什么时候改的——配置变更必须可追溯，
--      否则「为什么突然限流变严了」这类问题没法查；
--   4. 不带默认值 INSERT：缺行即「用环境变量/代码默认值」，
--      这样删掉某个 key 就能恢复默认，不必造一个「默认值」哨兵。

BEGIN;

CREATE TABLE IF NOT EXISTS runtime_config (
    key        TEXT        PRIMARY KEY,
    -- value 是 JSON 编码后的值（如 120 / "yaan" / ["a","b"]）。
    value      JSONB       NOT NULL,
    -- 这一项是什么、影响什么、什么时候生效——写进库而不是只写代码注释，
    -- 因为改配置的是运维，他看不到代码。
    note       TEXT        NOT NULL DEFAULT '',
    updated_by TEXT        NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
