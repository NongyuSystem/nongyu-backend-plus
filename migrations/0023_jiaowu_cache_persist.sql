-- 教务缓存持久层（L2）。
--
-- 为什么需要：回传数据此前只存 Redis（30 天 TTL）。Redis 丢数据
-- （容器重建、内存淘汰、误 flush）时，学生必须重新去教务取一遍，
-- 而后端取数意味着 CAS 三跳换票——既是学校侧能观察到的异常行为，
-- 也是用户可感知的等待。稳定类（课表/成绩等）一学期内基本不变，
-- 因 Redis 丢失而重取完全没必要。
--
-- 与 Redis 的分工：Redis 是热读层，本表是冷备存档。
-- 读路径先查 Redis，未命中再查本表，命中后回填 Redis。
--
-- 保留期按数据分级（由应用层写入 expires_at）：
--   稳定类 180 天（学期 + 宽限），其它 30 天。
-- 不用统一 TTL 的原因：已出分的成绩和「今天的通知」保质期差两个数量级，
-- 一刀切要么浪费空间，要么过早丢弃。

CREATE TABLE IF NOT EXISTS jiaowu_cache_persist (
    id          bigserial PRIMARY KEY,
    -- 学生学号。公共类数据用固定的全站键（不是学号）。
    user_id     text        NOT NULL,
    -- 受控词表里的类型名（course / score / notice ...），存字符串而非枚举，
    -- 便于类型演进时旧行仍可读。
    data_type   text        NOT NULL,
    -- 客户端回传并通过 schema 校验的结构化 JSON（原样字节）。
    payload     jsonb       NOT NULL,
    -- 数据在教务侧的取数时刻（由客户端回传声明，服务端盖章写入时记录）。
    -- 判定新鲜度用它，不是入库时刻。
    fetched_at  timestamptz NOT NULL,
    -- 保留截止时刻，由应用层按数据分级算好写入。清理任务按它删。
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    -- 一个用户一个类型只留一条（最新覆盖），upsert 靠这个约束。
    CONSTRAINT jiaowu_cache_persist_user_type_key UNIQUE (user_id, data_type)
);

-- 清理任务扫过期行：按 expires_at 索引，避免全表扫。
CREATE INDEX IF NOT EXISTS jiaowu_cache_persist_expires_idx
    ON jiaowu_cache_persist (expires_at);

-- 按用户查「这个人都缓存了哪些类型」（排查与运维用）。
CREATE INDEX IF NOT EXISTS jiaowu_cache_persist_user_idx
    ON jiaowu_cache_persist (user_id);
