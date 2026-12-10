-- 内容流回灌状态：记录「上次成功回灌」的时间
--
-- ## 用途
--
-- GET /feed 在「无条件第一页」时会判定：距上次回灌是否超过阈值（默认 10 分钟）。
-- 超了就随响应下发配方 + 票据，让客户端去抓 i川农再回灌。
--
-- ## 为什么是全局单行，不是按用户
--
-- 二课 actList 是**全校共用的活动列表**（不是每个人的私有视图）。
-- 一个人回灌后，全体用户看到的就是同一份新数据，没必要每人各自触发一次。
--
-- 若按用户记录，会出现「A 刚回灌完，B 打开 feed 又被要求回灌」的浪费——
-- 而且 B 抓回来的内容和 A 抓到的是同一份。
--
-- ## 为什么单独一张表而不是塞进 runtime_config
--
-- runtime_config 是运维可改的配置（key-value 文本）。
-- 这里是**运行时状态**（每次回灌都更新），混进去会让配置审计噪音变大，
-- 也容易被误当成可手改的配置。

BEGIN;

CREATE TABLE IF NOT EXISTS feed_ingest_state (
    -- 单行表：id 恒为 1，用 CHECK 约束钉死。
    --
    -- 用单行而不是「每行一个 dataType」：目前只有 actList 一个回灌源。
    -- 将来若有第二个源，再加一行 data_type 并去掉这个 CHECK。
    id              SMALLINT    PRIMARY KEY DEFAULT 1
                    CHECK (id = 1),

    -- 上次**成功**回灌的时刻。判定新鲜度用它。
    last_ingest_at  TIMESTAMPTZ,

    -- 上次**下发配方**的时刻。用于节流：防止同一个客户端反复触发抓取。
    --
    -- 与 last_ingest_at 分开的原因：下发了配方不代表客户端真的去抓了。
    -- 如果客户端拿了配方却不回灌，只看 last_ingest_at 会导致每次请求都下配方。
    last_offer_at   TIMESTAMPTZ,

    -- 上次回灌失败的时刻与原因（客户端上报或超时推断）。
    --
    -- 用于退避：连续失败时拉长下发间隔，避免打爆二课接口。
    last_fail_at    TIMESTAMPTZ,
    last_error      TEXT        NOT NULL DEFAULT '',

    -- 成功回灌的累计次数，便于观察客户端是否真的在抓。
    ingest_count    BIGINT      NOT NULL DEFAULT 0,

    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 插入单行（幂等）。
INSERT INTO feed_ingest_state (id) VALUES (1)
ON CONFLICT (id) DO NOTHING;

COMMIT;
