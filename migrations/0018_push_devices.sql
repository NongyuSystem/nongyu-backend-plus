-- 推送设备令牌（P3）
--
-- 设计要点见 docs/tech/方案-用户任务板.md §3.3。
--
-- 为什么不能复用 sessions.device_id：
-- sessions.device_id 是「会话顶替」的设备标识（换设备即顶掉旧会话），
-- 而 push token 是 APNs/FCM 平台下发、会随重装/清数据而轮换的东西。
-- 两者生命周期与语义都不同，混用会导致「换了会话却还在给旧设备推」。

CREATE TABLE IF NOT EXISTS push_devices (
    id           bigserial   PRIMARY KEY,
    user_id      bigint      NOT NULL,
    platform     text        NOT NULL CHECK (platform IN ('ios', 'android')),
    token        text        NOT NULL,

    -- APNs 的 sandbox / prod token 互不通用，填错会**静默丢推送**且极难排查。
    -- iOS 必填；Android 用 FCM 不需要，故允许 NULL。
    apns_env     text        CHECK (apns_env IS NULL OR apns_env IN ('sandbox', 'prod')),

    -- 关联 sessions.device_id：登出时据此精确禁用该设备的令牌。
    device_id    text        NOT NULL DEFAULT '',

    enabled      boolean     NOT NULL DEFAULT true,
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    created_at   timestamptz NOT NULL DEFAULT now(),

    -- ★ 唯一键是 token 本身，不是 (user_id, token)。
    --
    -- 理由：同一台设备换账号登录时，token 必须**改绑**到新 user_id，
    -- 而不是新增一行。否则用户 A 登出、B 登录后，A 的手机仍然会收到
    -- B 的作业提醒——这是信息泄漏，不是小毛病。
    CONSTRAINT uq_push_devices_token UNIQUE (token)
);

-- 按用户取「当前可用令牌」：只有启用的才需要扫。
CREATE INDEX IF NOT EXISTS idx_push_devices_user_enabled
    ON push_devices (user_id)
    WHERE enabled;

-- 登出时按 device_id 批量禁用。
CREATE INDEX IF NOT EXISTS idx_push_devices_device
    ON push_devices (device_id)
    WHERE enabled AND device_id <> '';
