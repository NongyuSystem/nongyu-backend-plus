-- 回灌防污染：标记来源 + 冲突计数 + 管理员核对状态。
--
-- ## 为什么要这三组列
--
-- 回灌端点 POST /feed/secondclass/activities 的输入全部来自客户端，
-- 后端零出站、无法核实「这个 id 对应的活动真的存在吗、标题真的是这个吗」。
-- 所以必须能追溯「这条是谁第一次提交的」，并让管理员能抽样核对。
--
-- ## 三个决定（维护者 2026-12-10 拍板）
--
-- 1. 只允许新增，不允许覆盖。同一 upstream id 第二次提交一律忽略。
--    理由：谁先写入谁定内容，否则后一个人能改写已有条目（投毒）。
-- 2. 冲突要记计数。忽略但记「有几个人提交过不同内容」，
--    管理员抽样时能看出可疑项——计数本身是免费的异常信号。
-- 3. 管理员随机抽 + 人工确认。后端不出站，所以真伪只能由人判断。

ALTER TABLE feed_items
    -- 首次提交者（用户 id）。爬虫/管理端导入时为空。
    ADD COLUMN IF NOT EXISTS first_submitted_by bigint,
    -- 首次进入的来源：ingest_token（客户端回灌）/ crawler / admin。
    -- 用来区分「用户声称的内容」与「我们自己抓的」，后者可信度高。
    ADD COLUMN IF NOT EXISTS first_submitted_via text,
    -- 被重复提交但内容不一致的次数（只计数，不改内容）。
    -- 0 表示没有被冲突过；非 0 是抽样核对的优先候选。
    ADD COLUMN IF NOT EXISTS conflict_count integer NOT NULL DEFAULT 0,
    -- 管理员核对状态：pending（未核对）/ verified（属实）/ suspicious（可疑）。
    -- 只有 pending 的会进入随机抽样池。
    ADD COLUMN IF NOT EXISTS review_status text NOT NULL DEFAULT 'pending',
    -- 核对人与核对时间（审计用；存 user_id 不存姓名，遵守无真实信息规则）。
    ADD COLUMN IF NOT EXISTS reviewed_by bigint,
    ADD COLUMN IF NOT EXISTS reviewed_at timestamptz;

-- 抽样池索引：只索引待核对的，避免全表扫。
-- 谓词里不能用 now()（非 IMMUTABLE，会 42P17），所以只按状态过滤。
CREATE INDEX IF NOT EXISTS idx_feed_review_pending
    ON feed_items (feed_at DESC)
    WHERE review_status = 'pending' AND deleted_at IS NULL;

-- 冲突计数非 0 的条目优先核对：这是最强的异常信号。
CREATE INDEX IF NOT EXISTS idx_feed_conflict
    ON feed_items (conflict_count DESC)
    WHERE conflict_count > 0 AND deleted_at IS NULL;

-- 按首次提交者查：管理员查「某人灌了哪些」时用。
CREATE INDEX IF NOT EXISTS idx_feed_submitter
    ON feed_items (first_submitted_by, feed_at DESC)
    WHERE first_submitted_by IS NOT NULL;

-- 回灌票据的一次性消费记录。
--
-- ## 为什么需要一张表而不是只用缓存
--
-- token 要求「严格一次性（用掉就废）」。用 Redis 做过期标记最省事，
-- 但缓存层在未配 Redis 时会降级为空——那时如果允许回灌，
-- 「一次性」就无法保证。落表可以保证：即使没有缓存，
-- 同 nonce 的第二次请求一定会被 UNIQUE 拦住。
--
-- 顺带的好处：事后能查「某个 token 提交了几次、提交了哪些 id」。
CREATE TABLE IF NOT EXISTS secondclass_ingest_tickets (
    -- nonce 是 token 里的随机段，全局唯一。
    nonce       text PRIMARY KEY,
    -- 签发者（与 token 里的 uid 一致）。用于核对 token 没被挪用。
    user_id     bigint NOT NULL,
    -- 该 ticket 允许的回灌 dataType（目前只有 actList）。
    data_type   text NOT NULL,
    issued_at   timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    -- 消费时刻；NULL 表示还没用。
    consumed_at timestamptz,
    -- 实际提交成功的条数（消费后回填，便于对账）。
    accepted    integer NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_ingest_tickets_user
    ON secondclass_ingest_tickets (user_id, issued_at DESC);

-- 过期清理用（管理员或定时任务按这个索引删）。
CREATE INDEX IF NOT EXISTS idx_ingest_tickets_expires
    ON secondclass_ingest_tickets (expires_at);
