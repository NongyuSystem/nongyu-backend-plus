-- 0015_school_sites.sql：校内网站清单（sites 业务域）。
--
-- 两张表：
--   school_sites  —— 站点主表（id 即客户端用的站点 id）
--   school_site_steps —— 每个站点的请求链路（JSONB 数组）
--
-- 取舍：
--   1. **不存 cookie 值**：cookie 由后端按请求链路现取、缓存（Redis，密文），
--      不落库；库里只存「怎么拿」的步骤；
--   2. **steps 用 JSONB 整体存**：一步是 {method,url,headers,body,cookieFrom}，
--      整体读写比一列一步简单，且改链路结构不需改表；
--   3. **URL 限定校内 https**：写入口用应用层 ValidateSiteURL 校验，
--      防止这个接口变成开放代理的地址源。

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
    site_id    BIGINT PRIMARY KEY REFERENCES school_sites (id) ON DELETE CASCADE,
    -- steps 是一个 JSON 数组，每项 {method,url,headers,body,cookieFrom}
    steps      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
