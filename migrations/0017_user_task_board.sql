-- 用户任务板（P1：持久化）
--
-- 设计要点见 docs/tech/方案-用户任务板.md。
--
-- 两条写路径字段集不相交：
--   - sync（客户端回传）写 eol 侧列：class_id/task_id/course_name/task_name/
--     task_type/deadline/status/can_submit/can_resubmit/fingerprint/last_synced_at
--   - ack（用户操作）只写用户态列：read_at/dismissed_at
-- 混写会导致「标记已读又被同步刷回未读」，因此两者在 store 层分开实现。

CREATE TABLE IF NOT EXISTS user_task_board (
    id             bigserial   PRIMARY KEY,
    user_id        bigint      NOT NULL,
    -- task_key = class_id || ':' || task_id
    --
    -- 为什么要有冗余的 task_key 列而不是只靠 (class_id, task_id) 唯一：
    -- 前端 ack 时只传 taskKey（一个字符串），用两列查要拆串；
    -- 且判重、日志、审计都以这个稳定标识为锚点。
    task_key       text        NOT NULL,
    class_id       text        NOT NULL,
    task_id        text        NOT NULL,

    course_name    text        NOT NULL DEFAULT '',
    task_name      text        NOT NULL,
    task_type      text        NOT NULL DEFAULT '',

    -- EOL 的 deadline 可为空（有些任务没有截止时间）
    deadline       timestamptz,

    -- unsubmitted | submitted | locked
    -- 不建 CHECK 约束：EOL 将来若新增状态，加约束会让整批同步失败；
    -- 取值校验放在 service 层（未知值直接拒绝该条，不影响其它条目）。
    status         text        NOT NULL,

    can_submit     boolean     NOT NULL DEFAULT false,
    can_resubmit   boolean     NOT NULL DEFAULT false,

    -- 内容指纹：sha256(task_key|task_name|deadline|status)
    -- 判新用它而不是「task_key 首次出现」——老师改截止时间时 task_key 不变
    -- 但必须提醒用户。
    fingerprint    text        NOT NULL,

    -- 用户态（只由 ack 写，sync 永不覆盖）
    read_at        timestamptz,
    dismissed_at   timestamptz,

    first_seen_at  timestamptz NOT NULL DEFAULT now(),
    last_synced_at timestamptz NOT NULL DEFAULT now(),

    -- 同一个用户不会有两条相同 task_key：这是 upsert 幂等的根。
    CONSTRAINT uq_user_task_board UNIQUE (user_id, task_key)
);

-- 任务板主查询：按用户取、按截止升序。
-- deadline 可空，NULL 在 ASC 排序里排最后（Postgres 默认 NULLS LAST），
-- 正好符合「无截止的任务排后面」的展示需求。
CREATE INDEX IF NOT EXISTS idx_user_task_board_user_deadline
    ON user_task_board (user_id, deadline);

-- 未读计数：只扫有未读的少量行
CREATE INDEX IF NOT EXISTS idx_user_task_board_unread
    ON user_task_board (user_id)
    WHERE read_at IS NULL AND dismissed_at IS NULL;

-- 同步水位：决定 recipes 要不要下发（距上次同步超过阈值才需要）。
CREATE TABLE IF NOT EXISTS user_task_sync_state (
    user_id          bigint      PRIMARY KEY,
    last_sync_at     timestamptz,
    last_recipe_at   timestamptz,
    -- 连续「本次没有新任务」的次数，用于逐步降低提醒频率。
    -- 注意不是「连续失败」——失败另有语义，别把两者混成一个计数。
    consecutive_miss integer     NOT NULL DEFAULT 0
);
