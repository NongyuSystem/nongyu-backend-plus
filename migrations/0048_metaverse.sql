-- 0048_metaverse.sql：农屿元宇宙（3D 房间、地图分块清单、皮肤模型元数据）。
--
-- 落点：internal/metaverse/，规格见 docs/specs/spec-农屿元宇宙.md。
-- 大文件（.glb 地图分块与皮肤模型）一律放对象存储（MinIO / ObjectStore），
-- 本表只存元数据与版本清单原文（manifest_json TEXT 原样透传）。

BEGIN;

-- 1. 地图主记录（管理员维护的 3D 静态场景）
CREATE TABLE IF NOT EXISTS metaverse_maps (
    id              BIGSERIAL PRIMARY KEY,
    map_key         TEXT        NOT NULL UNIQUE,
    display_name    TEXT        NOT NULL,
    current_version INT         NOT NULL DEFAULT 0,
    spawn_json      JSONB       NOT NULL DEFAULT '[0,0,0]'::jsonb,
    bounds_json     JSONB       NOT NULL DEFAULT '{"minX":-100,"maxX":100,"minY":-20,"maxY":100,"minZ":-100,"maxZ":100}'::jsonb,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. 地图版本清单（每次发布一条，manifest_json 原文透传）
CREATE TABLE IF NOT EXISTS metaverse_map_versions (
    id            BIGSERIAL PRIMARY KEY,
    map_id        BIGINT      NOT NULL REFERENCES metaverse_maps(id) ON DELETE CASCADE,
    version       INT         NOT NULL,
    manifest_json TEXT        NOT NULL,
    published_by  BIGINT,
    published_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (map_id, version)
);

-- 3. 房间元数据（公共房模板与个人房间；运行态 RoomActor 懒加载、空房回收）
CREATE TABLE IF NOT EXISTS metaverse_rooms (
    id            BIGSERIAL PRIMARY KEY,
    room_key      TEXT        NOT NULL UNIQUE,
    room_type     TEXT        NOT NULL CHECK (room_type IN ('public', 'personal')),
    map_id        BIGINT      NOT NULL REFERENCES metaverse_maps(id),
    owner_user_id BIGINT,
    title         TEXT        NOT NULL,
    visibility    TEXT        NOT NULL DEFAULT 'public' CHECK (visibility IN ('public', 'friends', 'password', 'private')),
    password_hash TEXT        NOT NULL DEFAULT '',
    max_players   INT         NOT NULL DEFAULT 15 CHECK (max_players > 0 AND max_players <= 100),
    status        TEXT        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'archived')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_metaverse_rooms_type_status
    ON metaverse_rooms (room_type, status);

CREATE UNIQUE INDEX IF NOT EXISTS idx_metaverse_rooms_personal_owner
    ON metaverse_rooms (owner_user_id)
    WHERE room_type = 'personal' AND owner_user_id IS NOT NULL AND status = 'active';

-- 4. 用户 3D 皮肤模型元数据（文件本体在 ObjectStore: metaverse/avatars/{userId}/{sha256}.glb）
CREATE TABLE IF NOT EXISTS metaverse_avatars (
    id             BIGSERIAL PRIMARY KEY,
    user_id        BIGINT      NOT NULL,
    sha256         TEXT        NOT NULL,
    object_key     TEXT        NOT NULL,
    size_bytes     BIGINT      NOT NULL,
    triangle_count INT         NOT NULL DEFAULT 0,
    status         TEXT        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'rejected')),
    is_current     BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, sha256)
);

CREATE INDEX IF NOT EXISTS idx_metaverse_avatars_sha256
    ON metaverse_avatars (sha256);

CREATE INDEX IF NOT EXISTS idx_metaverse_avatars_user_current
    ON metaverse_avatars (user_id)
    WHERE is_current = TRUE AND status = 'active';

-- 5. 预留：个人房间家具摆放（JSON transform，不修改底图 .glb）
CREATE TABLE IF NOT EXISTS metaverse_room_props (
    id             BIGSERIAL PRIMARY KEY,
    room_id        BIGINT      NOT NULL REFERENCES metaverse_rooms(id) ON DELETE CASCADE,
    prop_id        TEXT        NOT NULL,
    model_id       TEXT        NOT NULL,
    transform_json JSONB       NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (room_id, prop_id)
);

-- 默认种子：主广场地图与公共房间入口
INSERT INTO metaverse_maps (map_key, display_name)
VALUES ('campus', '农屿主广场')
ON CONFLICT (map_key) DO NOTHING;

INSERT INTO metaverse_rooms (room_key, room_type, map_id, title, visibility, max_players)
SELECT 'plaza-1', 'public', id, '主广场 1 线', 'public', 15
FROM metaverse_maps
WHERE map_key = 'campus'
ON CONFLICT (room_key) DO NOTHING;

COMMIT;
