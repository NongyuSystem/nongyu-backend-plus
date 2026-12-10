-- 回填：把历史数据里 search_text 中的联系方式抹掉
--
-- ## 背景
--
-- 之前 submit.go 用**原始正文**拼 search_text，导致二课活动的联系人手机号
-- 进了搜索索引。摘要（summary）当时已经脱敏，所以问题不明显，
-- 但 search_text 是公共可查的——搜「15640」就能定位到具体的人。
--
-- 代码已修（改用 maskContacts），但**只对新数据生效**。
-- 实测库里 485 条历史数据仍带手机号，本迁移补这一次。
--
-- ## 为什么用 payload.phones 而不是正则
--
-- payload.phones / qqs / groupNos 里存的就是从正文提取出来的**精确值**
-- （实测与 search_text 里的完全一致）。用精确值替换不会误伤
-- ——正则可能把「活动编号」这类恰好 11 位数字的串也抹掉。
--
-- ## 为什么同时清 payload 里不需要的部分
--
-- 不清：payload.phones 是 icn 的数据，按隐私规则**应当保留**
-- （见 internal/content/feed/privacy.go）。
-- 这里只动 search_text，不动 payload。
--
-- ## 幂等性
--
-- 用 replace 把已知值换成空格，重复执行不会产生副作用
-- （第二次找不到原值，什么也不改）。

BEGIN;

-- 逐个来源类型处理，避免全表扫描时锁太久。
-- 只处理二课帖：其它来源的 search_text 来自标题/摘要，本就没有联系方式。
DO $$
DECLARE
    r RECORD;
    v TEXT;
    st TEXT;
    masked TEXT;
    updated INT := 0;
BEGIN
    FOR r IN
        SELECT id, search_text, payload
        FROM feed_items
        WHERE source_type = 'secondclass_post'
          AND search_text ~ '1[3-9][0-9]{9}'
    LOOP
        masked := r.search_text;

        -- 手机号
        IF r.payload ? 'phones' THEN
            FOR v IN SELECT jsonb_array_elements_text(r.payload->'phones') LOOP
                masked := replace(masked, v, ' ');
            END LOOP;
        END IF;

        -- QQ
        IF r.payload ? 'qqs' THEN
            FOR v IN SELECT jsonb_array_elements_text(r.payload->'qqs') LOOP
                masked := replace(masked, v, ' ');
            END LOOP;
        END IF;

        -- 群号
        IF r.payload ? 'groupNos' THEN
            FOR v IN SELECT jsonb_array_elements_text(r.payload->'groupNos') LOOP
                masked := replace(masked, v, ' ');
            END LOOP;
        END IF;

        IF masked <> r.search_text THEN
            UPDATE feed_items SET search_text = masked WHERE id = r.id;
            updated := updated + 1;
        END IF;
    END LOOP;

    RAISE NOTICE 'search_text 脱敏回填：处理 % 条', updated;
END $$;

COMMIT;
