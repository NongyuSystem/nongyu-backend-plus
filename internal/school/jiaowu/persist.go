package jiaowu

// 缓存持久层（L2）：把回传数据同时落 Postgres，Redis 丢失时从库里恢复。
//
// ## 为什么需要它
//
// 现有实现只把回传数据放在 Redis（30 天 TTL）。Redis 一旦丢数据——
// 容器重建、内存淘汰、误 flush、TTL 到期——学生就得重新去教务取一遍。
// 而「重新取」意味着 cache_miss → 后端换票（CAS 三跳）→ 客户端打教务，
// 这既是学校侧能观察到的异常行为，也是用户可感知的等待。
//
// 稳定类（课表/成绩/进度/排名/培养方案/学籍）一学期内基本不变，
// 让它们因为 Redis 丢失而重取，代价高且完全没必要。
//
// ## 与 Redis 的分工
//
//	L1 Redis     —— 热读。命中就直接返回，不回表。
//	L2 Postgres  —— 冷备。只有 L1 未命中时才查。
//
// 写入时**两边都写**（Redis 失败不阻塞 PG，PG 失败不阻塞 Redis）：
// 任何一边挂了都不影响正常读写，只是退化为单层。
//
// ## 为什么不干脆用 PG 替掉 Redis
//
// Redis 的读延迟比 PG 低一个数量级，且高频读取不该给主库加压力。
// PG 在这里的角色是「不会丢的存档」，不是「主存储」。
//
// ## 保质期
//
// 按数据语义分级，不是统一一个数字：
//
//	stable（学期内不变）  —— 保留到学期末 + 宽限 30 天（约半年）
//	其它                  —— 保留 30 天（与 Redis 的 staleMaxAge 对齐）
//
// 已出分的成绩这类「历史定值」实际永远不会再变，但按学期滚动清理
// 比按「永不删除」更安全：万一教务改分（补考、成绩更正），
// 下学期自然重取，不会让用户永远看到旧值。

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// PersistStore 是缓存持久层的契约。
//
// 只依赖接口不绑 pgx：测试可注入内存实现，装配层注入 PG 实现。
type PersistStore interface {
	// Save 写入或覆盖一条缓存记录。
	// expiresAt 是保留截止时刻，过期的记录由清理任务删除。
	Save(ctx context.Context, rec PersistRecord) error
	// Load 读一条缓存记录。不存在时返回 (nil, nil)——不是错误。
	Load(ctx context.Context, userID string, dt DataType) (*PersistRecord, error)
	// Delete 删除一条（缓存失效时同步删，避免 L2 复活已失效的数据）。
	Delete(ctx context.Context, userID string, dt DataType) error
	// PurgeExpired 删除已过保留期的记录，返回删除条数。
	PurgeExpired(ctx context.Context, now time.Time, limit int) (int, error)
}

// PersistRecord 是持久层的一行。
type PersistRecord struct {
	UserID string
	// DataType 是受控词表里的类型名（不是 DataType 枚举，便于跨版本读取）。
	DataType string
	// Payload 是客户端回传并校验通过的结构化 JSON（原样字节）。
	Payload []byte
	// FetchedAt 是数据在教务侧的取数时刻，由客户端回传时声明。
	// 判定「新鲜度」用它，不是入库时刻。
	FetchedAt time.Time
	// ExpiresAt 是保留截止时刻（按数据分级算出）。
	ExpiresAt time.Time
}

// persistExpiresAt 返回该用户该类型一条缓存的**保留截止时刻**。
//
// 复用 semester.go 里那套「学期末 + 每用户哈希偏移」的逻辑，不另写一份：
// 两套口径若各算各的，迟早出现「读路径认为还有效、L2 已经删了」
// 或反之的矛盾——那正是这次要消除的。
//
// 三种情况：
//
//	稳定类 + 配了学期末 —— 与读路径**完全同一个失效时刻**（期末 + 用户偏移）。
//	                      过了这个点读路径本来就判 miss，L2 留着也没用。
//	其它类型            —— 取数时刻 + staleMaxAge（与 Redis 的 stale 上限对齐），
//	                      因为它们的失效由 TTL 新鲜度窗口决定，不是学期。
//	稳定类但没配学期末   —— 回落到 staleMaxAge。读路径在这种情况下也退化为
//	                      按 TTL 判断（见 CacheGet 的 IsStableDataType && len(semesterEnds)>0），
//	                      所以两边仍然一致。
//
// 注意多留的宽限：这里算的是「读路径判 miss 的时刻」，而清理可以稍晚一点，
// 让 fallback=1 的旧数据回落路径仍有机会用到。加 persistGrace。
func (s *Service) persistExpiresAt(userID string, dt DataType, fetchedAt time.Time) time.Time {
	if IsStableDataType(dt) && len(s.semesterEnds) > 0 {
		end := nextSemesterEndStrictlyAfter(fetchedAt, s.semesterEnds)
		expire := end.Add(time.Duration(userOffsetDays(userID)) * 24 * time.Hour)
		return expire.Add(persistGrace)
	}
	return fetchedAt.Add(staleMaxAge)
}

// persistGrace 是 L2 比「读路径失效点」多留的时间。
//
// 为什么不直接用失效点：CacheGet 的 fallback 路径（客户端上报取数失败）
// 允许 age ≤ staleMaxAge 的旧数据继续下发，稳定类也不例外。
// 若 L2 在读路径刚判 miss 时就把行删了，fallback 就再也没得回。
// 留一天足够覆盖这种回落，又不会让表长期留着没用的行。
const persistGrace = 24 * time.Hour

// BindPersistStore 接入持久层。未接入时行为与之前完全一致（只有 Redis）。
func (s *Service) BindPersistStore(p PersistStore) {
	s.persist = p
}

// persistSave 把一次回传同时写进持久层。
//
// 失败只记日志不返回错误：持久层是「锦上添花」，
// 它挂了不该让用户这次回传失败——Redis 已经写成功了。
//
// ⚠️ 落库的 user_id 用 **cacheDataKey 的口径**，不是调用方传的原始 userID：
// 公共类（全站共享）在 Redis 里键是 "public:<dt>"，若这里按真实学号落库，
// 管理端失效公共缓存时就删不到（它只知道 "public:<dt>"），
// 旧数据会从 L2 复活给全校。这个口径必须与 Redis 完全一致。
func (s *Service) persistSave(ctx context.Context, userID string, dt DataType, payload []byte, fetchedAt time.Time) {
	if s.persist == nil {
		return
	}
	rec := PersistRecord{
		UserID:    persistUserID(userID, dt),
		DataType:  string(dt),
		Payload:   payload,
		FetchedAt: fetchedAt,
		ExpiresAt: s.persistExpiresAt(userID, dt, fetchedAt),
	}
	if err := s.persist.Save(ctx, rec); err != nil {
		s.logger.Warn("缓存持久层写入失败（不影响本次回传）",
			"dataType", string(dt), "err", err)
	}
}

// persistUserID 把 userID 归一成与 Redis 键一致的持久层分区键。
//
// 公共类返回 "public"（不是学号）：它们是全站共享的一条数据，
// 按学号落库会产生 N 份相同副本，且管理端失效时删不干净。
func persistUserID(userID string, dt DataType) string {
	if IsPublicDataType(dt) {
		return "public"
	}
	return userID
}

// persistLoad 从持久层恢复一条缓存。
//
// 返回 (nil, nil) 表示库里也没有。读失败按未命中处理并记日志：
// 不能因为持久层抖动就让请求失败，那比 cache_miss 更糟。
func (s *Service) persistLoad(ctx context.Context, userID string, dt DataType) *cachedEntry {
	if s.persist == nil {
		return nil
	}
	// 与 persistSave 同一套分区口径：公共类查 "public"，不是学号。
	rec, err := s.persist.Load(ctx, persistUserID(userID, dt), dt)
	if err != nil {
		if !errors.Is(err, ErrPersistNotFound) {
			s.logger.Warn("缓存持久层读取失败，按未命中处理", "dataType", string(dt), "err", err)
		}
		return nil
	}
	if rec == nil {
		return nil
	}
	var entry cachedEntry
	if err := json.Unmarshal(rec.Payload, &entry); err != nil {
		s.logger.Warn("持久层内容无法解析，忽略", "dataType", string(dt), "err", err)
		return nil
	}
	// 以库里的 FetchedAt 为准：它记录的是取数时刻，不是入库时刻。
	if entry.FetchedAt.IsZero() {
		entry.FetchedAt = rec.FetchedAt
	}
	return &entry
}

// ErrPersistNotFound 表示持久层里没有这条记录（不是故障）。
var ErrPersistNotFound = errors.New("jiaowu: 持久层无此记录")

// persistDelete 在缓存失效时同步删除持久层记录。
//
// 必须删：否则用户主动失效后，下一次读会从 L2 把旧数据「复活」出来，
// 表现为「点了刷新还是旧数据」——比不刷新更让人困惑。
func (s *Service) persistDelete(ctx context.Context, userID string, dt DataType) {
	if s.persist == nil {
		return
	}
	// 与 persistSave 同一套分区口径，否则删不到。
	if err := s.persist.Delete(ctx, persistUserID(userID, dt), dt); err != nil && !errors.Is(err, ErrPersistNotFound) {
		s.logger.Warn("缓存持久层删除失败", "dataType", string(dt), "err", err)
	}
}

// restoreToRedis 把持久层的数据写回 Redis（L1 未命中、L2 命中时调用）。
//
// 写回失败不影响本次返回：数据已经从 L2 读到了，直接给用户即可。
// 下次请求还会再走一次 L2，代价可接受。
func (s *Service) restoreToRedis(ctx context.Context, userID string, dt DataType, entry cachedEntry) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if err := s.cache.Set(ctx, cacheDataKey(userID, dt), raw, redisRetention); err != nil {
		s.logger.Warn("持久层数据回填 Redis 失败", "dataType", string(dt), "err", err)
	}
}

// retentionOf 返回该类型的保留时长（运维核对用，仅对非稳定类有意义）。
//
// 稳定类的保留期取决于「写入时刻落在哪个学期」+ 用户偏移，
// 不是固定时长——要算那个用 persistExpiresAt。
func retentionOf(dt DataType) time.Duration {
	if IsStableDataType(dt) {
		// 稳定类的时长是动态的，这里只给一个名义值供日志展示。
		return 0
	}
	return staleMaxAge
}
