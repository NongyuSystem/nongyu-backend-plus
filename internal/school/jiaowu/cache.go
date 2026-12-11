// Package jiaowu 的缓存子域：回传校验、命中直返、stale 回落、失效节流。
//
// 对应决议：#40（端点与信封）、#41（schema 校验）、#32（键/TTL/stale/空值）、
// #34（失效与 60 秒间隔）、#39（错误码映射）。
//
// 关于「TTL 与 7 天 stale 上限」的一处实现取舍（必须显式说明，否则两个数字互相抵销）：
//
//   - #32 定了每类数据的 TTL（通知 10 分钟 / 考试 30 分钟 / 其余 1 小时）；
//   - 同时又定了 stale 旧数据的硬上限 7 天。
//
// 如果把这组 TTL 直接当 Redis 的过期时间，缓存在 10 分钟后就物理消失，
// 「7 天上限」永远触发不到，stale 回落也基本没机会用上（放假回来一定读不到旧课表）。
// 因此这里把两个数字拆成两个语义：
//
//	Redis TTL      = staleMaxAge 多留一天缓冲 —— 数据最多留 7 天（承载「再旧就不给」）
//	新鲜度窗口      = 每类的 TTL（dataTypeSpec.ttl）—— 决定正常 GET 会不会判 miss
//
// 于是：
//   - 正常 GET：age ≤ 新鲜度窗口 → 命中（stale=false）；超过 → cache_miss，让客户端去取新数据。
//   - 回传失败后带 fallback=1 再取：age ≤ 7 天 → 下发旧数据并标 stale=true（#32 只允许
//     「客户端上报失败」触发 stale=true，所以正常 GET 不会返回 stale=true）。
//
// 这个拆法让 #32 的两个数字都真正生效，且不改变它对外的语义。
package jiaowu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// CacheStore 是平台层缓存存储契约在本包的别名（issue #72）。
//
// 契约已上移到 internal/platform：二课等其它业务域可直接依赖
// platform.CacheStore，无需 import 教务域；本包保留此别名，使既有引用
// （Service.cache、BindCache、测试 memCache）一行不改、行为完全不变。
type CacheStore = platform.CacheStore

const (
	// staleMaxAge 是旧数据下发的硬上限（原 #32 定 7 天，2026-11-23 改为 30 天）。
	// 30 天覆盖整个假期 + 学期初切换空窗，客户端取数失败时仍能读一个月内旧课表。
	staleMaxAge = 30 * 24 * time.Hour

	// redisRetention 是写进 Redis 的实际存活时间。
	// 比 staleMaxAge 多留一天：RedisCache.Set 会给 TTL 加抖动（默认 ±20%），
	// 若正好写 staleMaxAge，抖动可能把它压到 30 天以下，让最后一段窗口凭空消失。
	// 精确的「30 天」由读路径按 fetchedAt 判定，不依赖 Redis 何时淘汰。
	redisRetention = staleMaxAge + 24*time.Hour

	// refreshInterval 是同一用户同一 dataType 的失效间隔（#34 定 60 秒）。
	refreshInterval = 60 * time.Second

	// maxSubmitBytes 是回传体上限（#40 定 1 MiB）。handler 用 MaxBytesReader 兜住。
	maxSubmitBytes = 1 << 20
)

// 缓存子域的哨兵错误，供 handler 稳定映射 HTTP 状态与错误码。
var (
	// ErrCacheUnavailable 表示本进程没有配置缓存层（REDIS_ADDR 为空）。
	ErrCacheUnavailable = errors.New("jiaowu: 缓存层未配置")
	// ErrCacheMiss 表示没有可下发的数据（从未写过、已过新鲜度窗口，或已超 7 天）。
	ErrCacheMiss = errors.New("jiaowu: 缓存未命中")
	// ErrRefreshTooSoon 表示在刷新间隔内重复请求失效（#34 的 429）。
	ErrRefreshTooSoon = errors.New("jiaowu: 刷新过于频繁")
	// ErrPublicCacheAdminOnly 表示公共类缓存只能由管理员通过管理端失效。
	ErrPublicCacheAdminOnly = errors.New("jiaowu: 公共服务缓存仅管理员可失效")
)

// SchemaRejectedError 表示回传体形状校验未通过（#41 的 schema_rejected）。
//
// 单独成类型是为了让 handler 稳定映射成 400，而不是落进 500 兜底——
// 校验失败是「调用方数据不对」，不是「服务端内部错误」。
type SchemaRejectedError struct{ Reason error }

func (e *SchemaRejectedError) Error() string {
	return "jiaowu: 回传体形状校验未通过: " + e.Reason.Error()
}

func (e *SchemaRejectedError) Unwrap() error { return e.Reason }

// cachedEntry 是真正写进缓存的内容。
//
// FetchedAt 由服务端盖章，不采信客户端时间：否则客户端改系统时间就能绕过 7 天上限。
type cachedEntry struct {
	Payload       json.RawMessage `json:"payload"`
	Success       *bool           `json:"success,omitempty"`
	SchemaVersion int             `json:"schemaVersion"`
	FetchedAt     time.Time       `json:"fetchedAt"`
}

// CacheSnapshot 是一次缓存读取的结果，直接对应 GET 的响应信封。
type CacheSnapshot struct {
	Payload       json.RawMessage
	Success       *bool
	SchemaVersion int
	FetchedAt     time.Time
	Stale         bool
}

// cacheDataKey 返回 dataType 数据在缓存层的键（不含 platform 的全局前缀与 cache: 段）。
//
// 2026-11-18 分流：
//   - 公共类（IsPublicDataType）：全局键 `public:<dataType>`，所有学生共享一份，
//     由管理员维护的「取数账号」池抓取；只有管理员能通过管理端失效。
//   - 私有类：`<userID>:<dataType>`，按学生隔离，用学生自己的凭据抓。
//
// 早期版本一律带 userID（#37 N5「不引入全局共享键」）——那条约束针对的是
// 「用某个真实用户的 ID 当公共键」会串数据；这里用保留字 public 作全局命名空间，
// 与用户 ID 不冲突，不违背隔离原则。
func cacheDataKey(userID string, dt DataType) string {
	if IsPublicDataType(dt) {
		return "public:" + string(dt)
	}
	return userID + ":" + string(dt)
}

// cacheInvalidateKey 是失效节流标记的键，与数据键同域但不会碰撞。
func cacheInvalidateKey(userID string, dt DataType) string {
	return userID + ":invalidate:" + string(dt)
}

// BindCache 注入缓存能力。
//
// 为 nil 时缓存端点返回 503（ErrCacheUnavailable），而不是启动失败——
// 缓存层是可选依赖，与 platform.RedisCache「未配置即为 nil」的既有约定一致。
func (s *Service) BindCache(store CacheStore) {
	s.cache = store
}

// BindSchemaValidator 注入已编译的 schema 校验器。
func (s *Service) BindSchemaValidator(v *SchemaValidator) {
	s.schema = v
}

// cacheReady 检查缓存写入/读取所需的两件能力是否就位。
func (s *Service) cacheReady() error {
	if s.cache == nil {
		return ErrCacheUnavailable
	}
	if s.schema == nil {
		return fmt.Errorf("jiaowu: schema 校验器未注入")
	}
	return nil
}

// CacheGet 读一次缓存。
//
// fallback=true 表示「客户端刚刚直连教务失败，请把旧数据给我」——只有这种调用会返回
// Stale=true（#32 把 stale 的触发方限定为「客户端上报失败」）。fallback=false 时，
// 数据一旦超过该类的新鲜度窗口就当未命中，让客户端去取新数据。
func (s *Service) CacheGet(ctx context.Context, userID string, dt DataType, fallback bool) (CacheSnapshot, error) {
	if s.cache == nil {
		return CacheSnapshot{}, ErrCacheUnavailable
	}

	raw, err := s.cache.Get(ctx, cacheDataKey(userID, dt))
	if err != nil {
		// Redis 本身出错（连接失败 / 熔断且未启用内存降级）。
		//
		// 这里是 L2 **最该发挥作用**的场景：Redis 挂了，但库里数据还在。
		// 改动前只把 err 往上抛，学生看到的是 500/503 或被迫重新去教务取。
		// 现在先试 L2，读到了就正常返回（回填 Redis 会失败，忽略即可）。
		if entry := s.persistLoad(ctx, userID, dt); entry != nil {
			if snap, ok := s.freshnessOf(userID, dt, *entry, fallback); ok {
				s.logger.Warn("Redis 读失败，已用持久层数据兜底",
					"dataType", string(dt), "err", err)
				// 不回填：Redis 正不可用，回填必然失败且徒增噪音。
				return snap, nil
			}
		}
		// L2 也没有可用数据，才把原始错误抛上去。
		return CacheSnapshot{}, err
	}
	if len(raw) == 0 {
		// L1（Redis）未命中：回 L2 持久层找。
		//
		// 这是持久层存在的意义——Redis 丢数据（重建/淘汰/flush）时，
		// 数据还在库里，用户不必重新去教务取，后端也不必再换票。
		if entry := s.persistLoad(ctx, userID, dt); entry != nil {
			// 判定新鲜度用的是 FetchedAt，与 L1 命中走完全相同的规则。
			if snap, ok := s.freshnessOf(userID, dt, *entry, fallback); ok {
				// 顺手回填 L1，让后续请求走快路径。
				s.restoreToRedis(ctx, userID, dt, *entry)
				return snap, nil
			}
		}
		return CacheSnapshot{}, ErrCacheMiss
	}

	var entry cachedEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		// 缓存里躺着解不开的东西：当未命中，并顺手清掉，避免后续每次都读坏值。
		s.logger.Warn("缓存内容无法解析，按未命中处理并清除", "dataType", string(dt), "err", err)
		if derr := s.cache.Delete(ctx, cacheDataKey(userID, dt)); derr != nil {
			s.logger.Warn("清除坏缓存失败", "dataType", string(dt), "err", derr)
		}
		// 坏值清掉后仍可尝试 L2。
		if e := s.persistLoad(ctx, userID, dt); e != nil {
			if snap, ok := s.freshnessOf(userID, dt, *e, fallback); ok {
				// 与上面的正常 L2 路径一样回填 Redis：
				// 坏值已经删掉了，不回填的话下次还要再走一遍 L2。
				s.restoreToRedis(ctx, userID, dt, *e)
				return snap, nil
			}
		}
		return CacheSnapshot{}, ErrCacheMiss
	}

	if snap, ok := s.freshnessOf(userID, dt, entry, fallback); ok {
		return snap, nil
	}
	return CacheSnapshot{}, ErrCacheMiss
}

// freshnessOf 判断一条缓存记录是否还能下发，并给出快照。
//
// 抽成独立函数是为了让 L1（Redis）与 L2（持久层）**共用同一套新鲜度规则**——
// 两边各写一份迟早会漂移，出现「Redis 判 miss、库里判命中」这种诡异行为。
func (s *Service) freshnessOf(userID string, dt DataType, entry cachedEntry, fallback bool) (CacheSnapshot, bool) {
	age := s.clock.Now().Sub(entry.FetchedAt)
	if age < 0 {
		// fetchedAt 在未来（时钟回拨或外部写入）：当成刚写入，避免负年龄绕过上限。
		age = 0
	}

	if fallback {
		// 回落路径：只受 staleMaxAge 硬上限约束。
		if age > staleMaxAge {
			return CacheSnapshot{}, false
		}
		return snapshotOf(entry, true), true
	}

	// 正常路径：判断缓存是否还「新鲜」。
	//   - 不缓存类型（ttlNone）：一律判 miss。这类数据每次提交都会变，
	//     缓存会让用户看到「已评价」却仍能再评、或反之；
	//   - 稳定类 + 已绑定学期末配置：写入后整个学期命中，到学期末+用户偏移才判 miss；
	//   - 其它情况：仍按该类的 TTL 新鲜度窗口（数据留在缓存里供 fallback 用）。
	if dt.TTL() == ttlNone {
		// 显式判断而不是靠 `age > -1ns` 恒真：后者虽然结果相同，
		// 但让人误以为「数据过期」，掩盖了「这个类型压根不缓存」这个设计意图。
		return CacheSnapshot{}, false
	}
	if IsStableDataType(dt) && len(s.semesterEnds) > 0 {
		if stableCacheExpired(s.clock.Now(), entry.FetchedAt, userID, s.semesterEnds) {
			return CacheSnapshot{}, false
		}
	} else if age > dt.TTL() {
		return CacheSnapshot{}, false
	}
	return snapshotOf(entry, false), true
}

// CacheSubmit 校验并写入一次回传。
//
// 顺序是「先校验再写」：校验不过就回 schema_rejected，且**一个字节都不写**，
// 保证坏数据永远不会顶掉能读的旧数据（#41 Q5）。
func (s *Service) CacheSubmit(ctx context.Context, userID string, dt DataType, body []byte) (CacheSnapshot, error) {
	if err := s.cacheReady(); err != nil {
		return CacheSnapshot{}, err
	}
	// **公共类不接受客户端回传**。
	//
	// 8 个公共类型（notice/teachingNotice/competition/kaike/classroomInfo/
	// teacherInfo/teacherCourse/classroomCourse）共用全局键 `public:<dt>`，
	// 不带 userID。若不拦，任意学生提交一份形状合法的回传体就能覆盖
	// **全校共享**的缓存，而且 FetchedAt 由服务端盖章、对所有人表现为新鲜。
	//
	// 这与失效路径的口径一致：CacheInvalidate 早就判了
	// `IsPublicDataType(dt) → ErrPublicCacheAdminOnly`，写入侧漏了同一判断。
	// 公共类数据只由服务端代取后写入（见 publicCacheMiss）。
	if IsPublicDataType(dt) {
		s.audit(ctx, userID, "cache_submit", "public_cache_admin_only", string(dt))
		return CacheSnapshot{}, ErrPublicCacheAdminOnly
	}
	if len(body) > maxSubmitBytes {
		return CacheSnapshot{}, &SchemaRejectedError{Reason: fmt.Errorf("回传体超过 %d 字节", maxSubmitBytes)}
	}

	// 1) 形状校验（含 schemaVersion 必须为 1）。
	if err := s.schema.Validate(dt, body); err != nil {
		s.audit(ctx, userID, "cache_submit", "schema_rejected", string(dt))
		return CacheSnapshot{}, &SchemaRejectedError{Reason: err}
	}

	// 2) 抽出要缓存的字段。校验已通过，这里的字段一定存在且类型正确。
	var in struct {
		Payload       json.RawMessage `json:"payload"`
		Success       *bool           `json:"success"`
		SchemaVersion int             `json:"schemaVersion"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		// 理论上走不到：schema 已保证是合法 JSON 对象。
		s.audit(ctx, userID, "cache_submit", "schema_rejected", string(dt))
		return CacheSnapshot{}, &SchemaRejectedError{Reason: err}
	}

	entry := cachedEntry{
		Payload:       in.Payload,
		Success:       in.Success,
		SchemaVersion: in.SchemaVersion,
		FetchedAt:     s.clock.Now(), // 服务端盖章
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return CacheSnapshot{}, fmt.Errorf("jiaowu: 序列化缓存条目失败: %w", err)
	}

	// 先落持久层，再写 Redis。
	//
	// 顺序是刻意的：Redis 可能写失败（连接失败/熔断），而 L2 恰恰是
	// 这种情况下唯一能存住数据的地方。若先写 Redis 并在失败时 return，
	// 这次回传的数据就彻底丢了——学生刚取回来的数据白取，下次还得再去教务。
	//
	// 反过来（先 L2 后 Redis）最差情况是：L2 有数据、Redis 没有，
	// 下次读会从 L2 命中并回填——正是我们想要的行为。
	//
	// 存的是**完整的 entry 字节**（与 Redis 里那份完全一致），不是 in.Payload。
	// 早先存纯 payload 导致 L2 读回来时按 entry 结构解码失败、静默降级为
	// miss——单测覆盖不到，端到端才暴露。
	s.persistSave(ctx, userID, dt, raw, entry.FetchedAt)

	if err := s.cache.Set(ctx, cacheDataKey(userID, dt), raw, redisRetention); err != nil {
		// Redis 失败时**不再让整个回传失败**：数据已经安全落进 L2，
		// 下次读会从那里恢复。对客户端而言这次回传是成功的。
		//
		// 早先这里直接 return 错误，等于「Redis 一抖，用户白跑一趟教务」。
		s.logger.Warn("写 Redis 失败，数据已落持久层，本次回传仍视为成功",
			"dataType", string(dt), "err", err)
		s.audit(ctx, userID, "cache_submit", "redis_store_failed_persisted", string(dt))
		return snapshotOf(entry, false), nil
	}

	s.audit(ctx, userID, "cache_submit", "ok", string(dt))
	return snapshotOf(entry, false), nil
}

// CacheInvalidate 让该用户该类型的缓存失效（#34）。
//
// 公共类（全站共享键）不允许普通端点失效——只有管理员通过管理端
// /admin/jiaowu/public-cache/:dataType 能删，避免任一学生清掉全校缓存。
// 私有类只删本用户该 dataType 的键：零出站、不级联。同一用户同一类型 60 秒内
// 只允许一次，用缓存层的 SET NX 做间隔标记（节流而非互斥）。
func (s *Service) CacheInvalidate(ctx context.Context, userID string, dt DataType) error {
	if IsPublicDataType(dt) {
		return ErrPublicCacheAdminOnly
	}
	if s.cache == nil {
		return ErrCacheUnavailable
	}

	acquired, err := s.cache.TryAcquire(ctx, cacheInvalidateKey(userID, dt), refreshInterval)
	if err != nil {
		return fmt.Errorf("jiaowu: 刷新节流判定失败: %w", err)
	}
	if !acquired {
		// 两种情况都会落到这里：真在窗口内重复请求，或缓存层熔断。
		// 熔断时 TryAcquire 返回 (false, nil)，此处同样回 429——保守选择：
		// 宁可让客户端等一会儿，也不在缓存层故障时放开失效洪峰。
		s.audit(ctx, userID, "cache_invalidate", "too_soon", string(dt))
		return ErrRefreshTooSoon
	}

	// 先删持久层，再删 Redis。
	//
	// 顺序要紧：Redis 删除可能失败（连接失败/熔断），若先删 Redis 并在
	// 失败时 return，L2 里那份就留下来了——用户点「刷新」后下次读会从
	// L2 把旧数据复活，表现为「刷新了还是旧数据」，比不刷新更让人困惑。
	//
	// 先删 L2 最差情况是：L2 删了、Redis 没删掉，用户这次仍读到旧值，
	// 但下次 Redis TTL 到期或删除重试成功后就好了。方向是对的。
	s.persistDelete(ctx, userID, dt)

	if err := s.cache.Delete(ctx, cacheDataKey(userID, dt)); err != nil {
		// 不再让整个失效请求失败：L2 已清，用户重试时会走到 L2 未命中。
		// 但要把情况记清楚，运维排查时能看出是 Redis 侧的抖动。
		s.logger.Warn("删 Redis 失败，持久层已清", "dataType", string(dt), "err", err)
		s.audit(ctx, userID, "cache_invalidate", "redis_delete_failed", string(dt))
		return nil
	}

	s.audit(ctx, userID, "cache_invalidate", "ok", string(dt))
	return nil
}

// InvalidatePublicCache 删除公共类全站共享键。仅供管理端调用，
// 不做普通失效的 60 秒节流（管理员主动清理不应被限流）。
func (s *Service) InvalidatePublicCache(ctx context.Context, dt DataType) error {
	if !IsPublicDataType(dt) {
		return fmt.Errorf("jiaowu: %s 不是公共服务类型", dt)
	}
	if s.cache == nil {
		return ErrCacheUnavailable
	}

	// 先删持久层，理由同 CacheInvalidate：Redis 删除可能失败，
	// 先删 L2 才能保证「旧数据不会从库里复活」。
	// 公共类是**全站共享键**，复活是复活给全校，比私有类更要紧。
	s.persistDelete(ctx, "", dt)

	if err := s.cache.Delete(ctx, cacheDataKey("", dt)); err != nil {
		s.logger.Warn("删公共缓存 Redis 失败，持久层已清", "dataType", string(dt), "err", err)
		s.audit(ctx, "", "public_cache_invalidate", "redis_delete_failed", string(dt))
		return nil
	}

	s.audit(ctx, "", "public_cache_invalidate", "ok", string(dt))
	return nil
}

// RefreshRetryAfter 返回「刷新过于频繁」时建议客户端等待的秒数。
func RefreshRetryAfter() int { return int(refreshInterval / time.Second) }

// snapshotOf 把缓存的内部条目转成对外快照。
func snapshotOf(entry cachedEntry, stale bool) CacheSnapshot {
	return CacheSnapshot{
		Payload:       entry.Payload,
		Success:       entry.Success,
		SchemaVersion: entry.SchemaVersion,
		FetchedAt:     entry.FetchedAt,
		Stale:         stale,
	}
}
