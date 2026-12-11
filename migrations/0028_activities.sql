-- 0028_activities.sql：农屿活动主表。
--
-- 每个活动是一个小型独立前端（dist 压缩包解压至 MinIO）+ 可选独立物理临时表
-- （act_tmp_<activity_id>，由应用层按严格白名单 schema 动态 CREATE TABLE）。
--
-- 为什么动态物理表不建外键约束到 activities：
--   动态表在活动归档/销毁时会被 TRUNCATE 或 DROP TABLE，保持松耦合更易独立清理。

BEGIN;

CREATE TABLE IF NOT EXISTS activities (
    id               BIGSERIAL   PRIMARY KEY,
    title            TEXT        NOT NULL,
    summary          TEXT        NOT NULL DEFAULT '',
    description      TEXT        NOT NULL DEFAULT '',
    location         TEXT        NOT NULL DEFAULT '',

    starts_at        TIMESTAMPTZ NOT NULL,
    ends_at          TIMESTAMPTZ NOT NULL,

    -- 活动封面在 MinIO 中的对象键（如 activities/1/cover/banner.jpg）。
    cover_object_key TEXT        NOT NULL DEFAULT '',
    -- 活动前端 dist 解压后的 MinIO 目录前缀（如 activities/1/dist/）。
    dist_prefix      TEXT        NOT NULL DEFAULT '',

    -- 生命周期闭集：draft 草稿 / published 已发布 / archived 已归档下架。
    status           TEXT        NOT NULL DEFAULT 'draft'
                     CHECK (status IN ('draft', 'published', 'archived')),

    -- 动态临时物理表名（格式固定为 act_tmp_<id>，未启用临时库时为空串）。
    temp_table_name  TEXT        NOT NULL DEFAULT '',
    -- 临时表字段白名单定义（JSON 数组：[{name, type, required, label}]）。
    temp_schema      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    -- 是否限制同一用户在该活动临时表最多提交一条记录。
    unique_per_user  BOOLEAN     NOT NULL DEFAULT FALSE,

    -- 其他基础扩展字段（如主办方、标签、联系方式等）。
    extra            JSONB       NOT NULL DEFAULT '{}'::jsonb,

    published_at     TIMESTAMPTZ,
    created_by       BIGINT      NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at       TIMESTAMPTZ,

    CHECK (ends_at > starts_at),
    CHECK (temp_table_name = '' OR temp_table_name ~ '^act_tmp_[1-9][0-9]*$')
);

CREATE INDEX IF NOT EXISTS idx_activities_published
    ON activities (starts_at DESC, id DESC)
    WHERE deleted_at IS NULL AND status = 'published';

CREATE INDEX IF NOT EXISTS idx_activities_admin
    ON activities (created_at DESC, id DESC)
    WHERE deleted_at IS NULL;

COMMIT;
