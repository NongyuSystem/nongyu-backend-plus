-- 0015_school_sites.sql：校内网站清单（sites 业务域）。
--
-- 两张表：
--   school_sites       —— 站点主表（id 即客户端用的 cookie 罐 id）
--   school_site_steps  —— 每个站点「如何拿 cookie」的步骤
--
-- 三个刻意的取舍，改表前先读 internal/school/sites/contract.go 的包注释：
--   1. **不存 cookie 值、不存 cookie 罐名**：罐名就是 id，值是可冒用的活凭证，
--      任何情况下都不落库、不下发；本表只存「去哪拿、怎么拿」的步骤。
--   2. **URL 必须是校内 https 域名**：写入口用应用层的 ValidateSiteURL 校验，
--      DB 不加 CHECK（正则放在 SQL 里会与应用层判定分叉）；这张表不能被当成
--      开放代理的地址源。
--   3. **步骤跟随站点整体替换**：SetSteps 先删后插，没有独立的步骤 id 对外暴露，
--      客户端只拿到有序的步骤数组。

BEGIN;

CREATE TABLE IF NOT EXISTS school_sites (
    id          BIGSERIAL   PRIMARY KEY,
    name        TEXT        NOT NULL,
    url         TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    sort_order  INTEGER     NOT NULL DEFAULT 0,
    enabled     BOOLEAN     NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS school_sites_order_idx
    ON school_sites (enabled, sort_order ASC, id ASC);

CREATE TABLE IF NOT EXISTS school_site_steps (
    id         BIGSERIAL PRIMARY KEY,
    site_id    BIGINT      NOT NULL REFERENCES school_sites (id) ON DELETE CASCADE,
    step_index INTEGER     NOT NULL,
    title      TEXT        NOT NULL,
    url        TEXT        NOT NULL DEFAULT '',
    note       TEXT        NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS school_site_steps_order_idx
    ON school_site_steps (site_id, step_index ASC);

COMMIT;
