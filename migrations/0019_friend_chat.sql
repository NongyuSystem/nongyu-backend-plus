-- 0019_friend_chat.sql：好友域与实时聊天域的表。
--
-- 两个域各自独立（互不 import，协作只经装配层注入），因此表也互不外键：
--   - 好友域：friend_requests / friendships / user_blocks
--   - 聊天域：chat_conversations / chat_members / chat_messages
-- 「能不能聊」（是否好友、是否被拉黑）由装配层在**发送时**向好友域查询，
-- 不在库里用外键表达——否则删好友会级联删掉聊天记录，这不是我们要的语义。
--
-- 命名与类型口径沿用 0005/0006：snake_case、timestamptz、状态闭集用 CHECK。
-- 迁移只增不改（已发布的迁移文件不得再编辑）。

BEGIN;

-- ---------- 好友域 ----------

-- 好友申请。status 闭集：
--   pending   待处理
--   accepted  已同意（同时在 friendships 落两行）
--   rejected  已拒绝
--   canceled  申请人撤回，或因拉黑被系统作废
CREATE TABLE IF NOT EXISTS friend_requests (
    id           BIGSERIAL   PRIMARY KEY,
    from_user_id BIGINT      NOT NULL,
    to_user_id   BIGINT      NOT NULL,
    message      TEXT        NOT NULL DEFAULT '',
    status       TEXT        NOT NULL DEFAULT 'pending'
                 CHECK (status IN ('pending', 'accepted', 'rejected', 'canceled')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (from_user_id <> to_user_id)
);

-- 同一方向同一时刻只允许一条待处理申请（重复点「添加」落在存储层也是冲突，
-- 而不只靠服务层先查后写——先查后写在并发下会放过两条）。
CREATE UNIQUE INDEX IF NOT EXISTS uq_friend_requests_pending
    ON friend_requests (from_user_id, to_user_id)
    WHERE status = 'pending';

-- 「我收到的」「我发出的」两个列表各一个索引，按时间倒序翻页。
CREATE INDEX IF NOT EXISTS idx_friend_requests_to
    ON friend_requests (to_user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_friend_requests_from
    ON friend_requests (from_user_id, created_at DESC, id DESC);

-- 好友关系。**一段关系存两行**（A→B 与 B→A）：
-- 好友列表、「是不是好友」都只需按 user_id 单侧查，不必写 (a=? AND b=?) OR (a=? AND b=?)。
-- 两行必须在同一事务里写、同一事务里删，由仓储实现保证。
CREATE TABLE IF NOT EXISTS friendships (
    user_id    BIGINT      NOT NULL,
    friend_id  BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, friend_id),
    CHECK (user_id <> friend_id)
);

CREATE INDEX IF NOT EXISTS idx_friendships_user_created
    ON friendships (user_id, created_at DESC, friend_id DESC);

-- 拉黑。单向：A 拉黑 B 只表示 A 不想与 B 往来，但**生效是双向的**
-- （任一方向存在拉黑，双方都不能加好友 / 发消息），查询时用「任一方向」口径。
CREATE TABLE IF NOT EXISTS user_blocks (
    user_id    BIGINT      NOT NULL,
    blocked_id BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, blocked_id),
    CHECK (user_id <> blocked_id)
);

CREATE INDEX IF NOT EXISTS idx_user_blocks_blocked
    ON user_blocks (blocked_id);

-- ---------- 聊天域 ----------

-- 会话。type 闭集：direct 单聊 / group 群聊。
--
-- direct_key：单聊的幂等键，形如 "<小id>:<大id>"，对 (A,B) 与 (B,A) 相同。
--   群聊为 NULL。唯一索引保证两人之间**至多一个**单聊会话（并发「打开单聊」只会建一个）。
-- last_seq：会话内最后一条消息的序号，也是下一条消息分配序号的计数器。
--   序号只在会话内单调递增，由 `UPDATE ... SET last_seq = last_seq + 1 RETURNING` 原子分配，
--   消息排序、游标、已读位置全部以它为准，不依赖时间戳（时钟会回拨、同刻会撞）。
CREATE TABLE IF NOT EXISTS chat_conversations (
    id              BIGSERIAL   PRIMARY KEY,
    type            TEXT        NOT NULL CHECK (type IN ('direct', 'group')),
    direct_key      TEXT,
    title           TEXT        NOT NULL DEFAULT '',
    owner_id        BIGINT      NOT NULL DEFAULT 0,
    last_seq        BIGINT      NOT NULL DEFAULT 0,
    last_message_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((type = 'direct' AND direct_key IS NOT NULL)
        OR (type = 'group'  AND direct_key IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_chat_conversations_direct_key
    ON chat_conversations (direct_key)
    WHERE direct_key IS NOT NULL;

-- 会话成员。last_read_seq 是该成员的已读位置：
--   未读数 = 会话 last_seq - last_read_seq；
--   已读回执 = 其他成员的 last_read_seq >= 某消息 seq。
-- 成员退出 / 被移除时**物理删除该行**（失去访问权限即失去历史可见性）。
CREATE TABLE IF NOT EXISTS chat_members (
    conversation_id BIGINT      NOT NULL REFERENCES chat_conversations (id) ON DELETE CASCADE,
    user_id         BIGINT      NOT NULL,
    role            TEXT        NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'member')),
    last_read_seq   BIGINT      NOT NULL DEFAULT 0,
    joined_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (conversation_id, user_id)
);

-- 「我的会话列表」按 user_id 起头查。
CREATE INDEX IF NOT EXISTS idx_chat_members_user
    ON chat_members (user_id);

-- 聊天消息。kind 闭集：text / image。
-- client_msg_id：客户端生成的发送幂等键，弱网重发同一条不会落两行；
--   空串表示客户端没带，不参与去重。
CREATE TABLE IF NOT EXISTS chat_messages (
    id              BIGSERIAL   PRIMARY KEY,
    conversation_id BIGINT      NOT NULL REFERENCES chat_conversations (id) ON DELETE CASCADE,
    seq             BIGINT      NOT NULL,
    sender_id       BIGINT      NOT NULL,
    kind            TEXT        NOT NULL CHECK (kind IN ('text', 'image')),
    body            TEXT        NOT NULL DEFAULT '',
    attachment_key  TEXT        NOT NULL DEFAULT '',
    client_msg_id   TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 会话内序号唯一：并发发送即使绕过计数器也不会出现两条同序号。
CREATE UNIQUE INDEX IF NOT EXISTS uq_chat_messages_conv_seq
    ON chat_messages (conversation_id, seq);

-- 发送幂等：同一发送者在同一会话内，同一非空 client_msg_id 只落一行。
CREATE UNIQUE INDEX IF NOT EXISTS uq_chat_messages_client_msg
    ON chat_messages (conversation_id, sender_id, client_msg_id)
    WHERE client_msg_id <> '';

COMMIT;
