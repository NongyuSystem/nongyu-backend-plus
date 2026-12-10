package jiaowu

// 缓存持久层（L2）的守护测试。
//
// 核心场景只有三个，但每一个都关系到「Redis 丢了数据用户会不会受影响」：
//
//  1. Redis 未命中 + L2 命中 → 应返回数据（这是持久层存在的全部意义）
//  2. L2 命中后要回填 Redis（否则每次请求都回表，持久层反而拖慢）
//  3. 缓存失效时要同步删 L2（否则旧数据被「复活」）

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// memPersist 是 PersistStore 的内存实现。
type memPersist struct {
	rows    map[string]PersistRecord
	saveErr error
	loadErr error
	delErr  error
	purgeN  int
}

func newMemPersist() *memPersist {
	return &memPersist{rows: map[string]PersistRecord{}}
}

func (m *memPersist) key(userID, dt string) string { return userID + "|" + dt }

func (m *memPersist) Save(_ context.Context, rec PersistRecord) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.rows[m.key(rec.UserID, rec.DataType)] = rec
	return nil
}

func (m *memPersist) Load(_ context.Context, userID string, dt DataType) (*PersistRecord, error) {
	if m.loadErr != nil {
		return nil, m.loadErr
	}
	rec, ok := m.rows[m.key(userID, string(dt))]
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

func (m *memPersist) Delete(_ context.Context, userID string, dt DataType) error {
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.rows, m.key(userID, string(dt)))
	return nil
}

func (m *memPersist) PurgeExpired(_ context.Context, now time.Time, limit int) (int, error) {
	n := 0
	for k, rec := range m.rows {
		if n >= limit {
			break
		}
		if rec.ExpiresAt.Before(now) {
			delete(m.rows, k)
			n++
		}
	}
	m.purgeN += n
	return n, nil
}

// newPersistTestService 造一个配了 Redis(fake) + L2(mem) 的 Service。
func newPersistTestService(t *testing.T) (*Service, *fakeClock, *memCache, *memPersist) {
	t.Helper()
	clk := newFakeClock()
	cache := newMemCache(clk.Now)
	p := newMemPersist()
	s := &Service{
		clock:   clk,
		cache:   cache,
		persist: p,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return s, clk, cache, p
}

func entryBytes(t *testing.T, fetchedAt time.Time, payload string) []byte {
	t.Helper()
	e := cachedEntry{
		Payload:   json.RawMessage(payload),
		FetchedAt: fetchedAt,
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	return raw
}

// 核心场景：Redis 没数据，但 L2 有 —— 必须命中，而不是 cache_miss。
func TestPersist_RedisMissFallsBackToL2(t *testing.T) {
	s, clk, cache, p := newPersistTestService(t)
	user := "202502204"

	// Redis 空；L2 里有一条刚写入的课表。
	payload := `{"courses":[{"name":"高等数学"}]}`
	if err := p.Save(context.Background(), PersistRecord{
		UserID:    user,
		DataType:  string(DataTypeCourse),
		Payload:   entryBytes(t, clk.Now(), payload),
		FetchedAt: clk.Now(),
		ExpiresAt: clk.Now().Add(180 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := s.CacheGet(context.Background(), user, DataTypeCourse, false)
	if err != nil {
		t.Fatalf("L2 有数据时不应 miss，实际：%v", err)
	}
	if string(snap.Payload) != payload {
		t.Fatalf("payload 不符：%s", snap.Payload)
	}

	// 应已回填 Redis，让下次请求走快路径。
	raw, err := cache.Get(context.Background(), cacheDataKey(user, DataTypeCourse))
	if err != nil || len(raw) == 0 {
		t.Fatalf("L2 命中后应回填 Redis，实际 raw=%d err=%v", len(raw), err)
	}
}

// L2 也没有 → 仍是 cache_miss（不能因为接了持久层就假装有数据）。
func TestPersist_BothMissIsStillMiss(t *testing.T) {
	s, _, _, _ := newPersistTestService(t)
	if _, err := s.CacheGet(context.Background(), "u1", DataTypeCourse, false); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("两边都没有时应是 ErrCacheMiss，实际：%v", err)
	}
}

// L2 的数据过期了，同样要 miss —— 持久层不是「永不失效」。
func TestPersist_L2RespectsFreshness(t *testing.T) {
	s, clk, _, p := newPersistTestService(t)
	user := "202502204"

	// 考试类不是稳定类，TTL 30 分钟。写一条 2 小时前的。
	old := clk.Now().Add(-2 * time.Hour)
	if err := p.Save(context.Background(), PersistRecord{
		UserID:    user,
		DataType:  string(DataTypeExam),
		Payload:   entryBytes(t, old, `{"exams":[]}`),
		FetchedAt: old,
		ExpiresAt: old.Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.CacheGet(context.Background(), user, DataTypeExam, false); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("超出新鲜度窗口应 miss，实际：%v", err)
	}
}

// 失效必须同步删 L2，否则旧数据会被「复活」。
func TestPersist_InvalidateDeletesL2(t *testing.T) {
	s, clk, _, p := newPersistTestService(t)
	user := "202502204"
	ctx := context.Background()

	// 先让 L2 有数据。
	if err := p.Save(ctx, PersistRecord{
		UserID:    user,
		DataType:  string(DataTypeCourse),
		Payload:   entryBytes(t, clk.Now(), `{"old":true}`),
		FetchedAt: clk.Now(),
		ExpiresAt: clk.Now().Add(180 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.CacheInvalidate(ctx, user, DataTypeCourse); err != nil {
		t.Fatalf("失效失败：%v", err)
	}

	// L2 里不该再有这条。
	if _, err := p.Load(ctx, user, DataTypeCourse); err != nil {
		t.Fatal(err)
	}
	rec, _ := p.Load(ctx, user, DataTypeCourse)
	if rec != nil {
		t.Fatal("失效后 L2 仍有数据，会导致旧数据被复活")
	}

	// 再读应该 miss。
	if _, err := s.CacheGet(ctx, user, DataTypeCourse, false); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("失效后应 miss，实际：%v", err)
	}
}

// 持久层故障不能让请求失败：降级为只有 Redis。
func TestPersist_StoreErrorDegradesGracefully(t *testing.T) {
	s, clk, cache, p := newPersistTestService(t)
	user := "202502204"
	ctx := context.Background()

	// Redis 有数据。
	if err := cache.Set(ctx, cacheDataKey(user, DataTypeCourse),
		entryBytes(t, clk.Now(), `{"ok":true}`), time.Hour); err != nil {
		t.Fatal(err)
	}
	// L2 读取直接报错。
	p.loadErr = errors.New("db down")

	snap, err := s.CacheGet(ctx, user, DataTypeCourse, false)
	if err != nil {
		t.Fatalf("L2 故障不应影响 L1 命中：%v", err)
	}
	if string(snap.Payload) != `{"ok":true}` {
		t.Fatalf("payload 不符：%s", snap.Payload)
	}
}

// 写入时 L2 失败也不能让回传失败（Redis 已经成功了）。
func TestPersist_SaveErrorDoesNotFailSubmit(t *testing.T) {
	s, _, _, p := newPersistTestService(t)
	validator, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("构造 schema 校验器失败：%v", err)
	}
	s.schema = validator
	user := "202502204"
	p.saveErr = errors.New("db down")

	// course 的 payload 必须是数组（schema 规定），元素至少要 courseName。
	body := `{"payload":[{"courseName":"高等数学"}],"success":true,"schemaVersion":1}`
	if _, err := s.CacheSubmit(context.Background(), user, DataTypeCourse, []byte(body)); err != nil {
		t.Fatalf("L2 写入失败不应让回传失败：%v", err)
	}
	// 确认 Redis 确实写成功了（这才叫「降级」而不是「两边都没写」）。
	if _, err := s.CacheGet(context.Background(), user, DataTypeCourse, false); err != nil {
		t.Fatalf("Redis 应写入成功：%v", err)
	}
}

// 回归测试：写入 L2 的必须是完整 entry，不是纯 payload。
//
// 早先 CacheSubmit 把 in.Payload（纯数组）存进 L2，而 persistLoad 按
// cachedEntry 结构解码 —— 解码失败被静默当作 miss，持久层等于白接。
// 单测当时没抓到（测试手工构造了正确的 entry），端到端才暴露。
//
// 这条测试走真实的 CacheSubmit 路径，然后**直接看 L2 里存了什么**。
func TestPersist_SaveStoresFullEntryNotRawPayload(t *testing.T) {
	s, clk, _, p := newPersistTestService(t)
	validator, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("构造 schema 校验器失败：%v", err)
	}
	s.schema = validator
	user := "202502204"
	ctx := context.Background()

	body := `{"payload":[{"courseName":"回归测试课"}],"success":true,"schemaVersion":1}`
	if _, err := s.CacheSubmit(ctx, user, DataTypeCourse, []byte(body)); err != nil {
		t.Fatalf("提交失败：%v", err)
	}

	rec, err := p.Load(ctx, user, DataTypeCourse)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil {
		t.Fatal("L2 里没有记录")
	}

	// 必须是能解码成 cachedEntry 的完整结构。
	var entry cachedEntry
	if err := json.Unmarshal(rec.Payload, &entry); err != nil {
		t.Fatalf("L2 存的不是完整 entry，解码失败：%v", err)
	}
	if entry.FetchedAt.IsZero() {
		t.Fatal("L2 里缺少 fetchedAt，读回来时无法判新鲜度")
	}
	if len(entry.Payload) == 0 {
		t.Fatal("L2 里缺少 payload 内容")
	}

	// 清空 Redis，确认能从 L2 读回来（这才是持久层的全部意义）。
	if err := s.cache.Delete(ctx, cacheDataKey(user, DataTypeCourse)); err != nil {
		t.Fatal(err)
	}
	snap, err := s.CacheGet(ctx, user, DataTypeCourse, false)
	if err != nil {
		t.Fatalf("Redis 清空后应从 L2 恢复，实际：%v", err)
	}
	if string(snap.Payload) != `[{"courseName":"回归测试课"}]` {
		t.Fatalf("恢复的内容不符：%s", snap.Payload)
	}
	_ = clk
}

// 回归测试：公共类的持久层分区键必须与 Redis 键口径一致。
//
// 公共类在 Redis 里的键是 "public:<dt>"（cacheDataKey 丢弃了学号）。
// 若 L2 按真实学号落库，管理端失效公共缓存时删不到（它只知道 public），
// 旧数据会从 L2 复活给全校——比私有类的问题严重得多。
func TestPersist_PublicDataTypeUsesSharedPartition(t *testing.T) {
	user := "202502204"

	// 不管传谁，公共类都归到同一个分区。
	if got := persistUserID(user, DataTypeNotice); got != "public" {
		t.Fatalf("公共类分区键应为 public，实际 %s", got)
	}
	if got := persistUserID("", DataTypeNotice); got != "public" {
		t.Fatalf("公共类分区键应与调用方无关，实际 %s", got)
	}
	// 私有类仍按学号分区。
	if got := persistUserID(user, DataTypeCourse); got != user {
		t.Fatalf("私有类分区键应为学号，实际 %s", got)
	}
}

// 公共类失效必须能删到 L2（分区键一致才能删）。
func TestPersist_InvalidatePublicDeletesSharedPartition(t *testing.T) {
	s, clk, _, p := newPersistTestService(t)
	ctx := context.Background()
	dt := DataTypeNotice

	// 模拟一次公共类回传（用真实学号提交，但应归到 public 分区）。
	if err := p.Save(ctx, PersistRecord{
		UserID:    persistUserID("202502204", dt),
		DataType:  string(dt),
		Payload:   entryBytes(t, clk.Now(), `{"notices":[]}`),
		FetchedAt: clk.Now(),
		ExpiresAt: clk.Now().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.InvalidatePublicCache(ctx, dt); err != nil {
		t.Fatalf("公共类失效失败：%v", err)
	}

	rec, err := p.Load(ctx, "public", dt)
	if err != nil {
		t.Fatal(err)
	}
	if rec != nil {
		t.Fatal("公共类失效后 L2 仍有数据，会复活给全校")
	}
}

// 保留期必须与读路径的失效判定**同源**。
//
// 这是这次复用的核心目的：两套口径各算各的，迟早出现
// 「读路径认为还有效、L2 已经删了」或反之的矛盾。
//
// 验证方式：对稳定类，persistExpiresAt 算出的时刻应当等于
// 「读路径判 miss 的时刻」+ persistGrace。
func TestPersist_ExpiresAtMatchesReadPathForStable(t *testing.T) {
	s, _, _, _ := newPersistTestService(t)
	// 绑定学期末配置（与生产默认一致：7-10、1-10）。
	s.semesterEnds = parseSemesterEndDates("07-10,01-10")
	user := "202502204"

	// 1 月 15 日写入 → 遇到的下一个学期末是当年 7 月 10 日。
	fetchedAt := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	got := s.persistExpiresAt(user, DataTypeCourse, fetchedAt)

	// 读路径的失效点：7-10 + 用户偏移。
	readExpire := nextSemesterEndStrictlyAfter(fetchedAt, s.semesterEnds).
		Add(time.Duration(userOffsetDays(user)) * 24 * time.Hour)

	want := readExpire.Add(persistGrace)
	if !got.Equal(want) {
		t.Fatalf("L2 保留期应与读路径同源\n  读路径失效点: %v\n  期望 expires: %v\n  实际 expires: %v",
			readExpire, want, got)
	}

	// 反向确认：L2 的删除时刻不早于读路径失效点（否则 fallback 没得回）。
	if got.Before(readExpire) {
		t.Fatalf("L2 保留期不应早于读路径失效点：%v < %v", got, readExpire)
	}
}

// 稳定类但没配学期末 → 回落到 staleMaxAge（与读路径的退化行为一致）。
func TestPersist_ExpiresAtFallsBackWithoutSemesterConfig(t *testing.T) {
	s, _, _, _ := newPersistTestService(t)
	// semesterEnds 为空（未配置）。
	fetchedAt := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	got := s.persistExpiresAt("202502204", DataTypeCourse, fetchedAt)
	want := fetchedAt.Add(staleMaxAge)
	if !got.Equal(want) {
		t.Fatalf("未配学期末时应回落到 staleMaxAge，期望 %v，实际 %v", want, got)
	}
}

// 非稳定类固定 staleMaxAge，与学期配置无关。
func TestPersist_ExpiresAtNonStableIgnoresSemester(t *testing.T) {
	s, _, _, _ := newPersistTestService(t)
	s.semesterEnds = parseSemesterEndDates("07-10,01-10")
	fetchedAt := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)

	got := s.persistExpiresAt("202502204", DataTypeExam, fetchedAt)
	want := fetchedAt.Add(staleMaxAge)
	if !got.Equal(want) {
		t.Fatalf("非稳定类应固定 staleMaxAge，期望 %v，实际 %v", want, got)
	}
}

// Redis 本身报错时，L2 必须能兜底。
//
// 这是 L2 最该发挥作用的场景：Redis 连接失败/熔断，但库里数据还在。
// 改动前这里直接把 err 抛上去，学生看到 500 或被迫重新去教务取。
func TestPersist_RedisErrorFallsBackToL2(t *testing.T) {
	s, clk, cache, p := newPersistTestService(t)
	user := "202502204"
	ctx := context.Background()

	// L2 里有数据。
	payload := `[{"courseName":"Redis挂了也要能读"}]`
	if err := p.Save(ctx, PersistRecord{
		UserID:    user,
		DataType:  string(DataTypeCourse),
		Payload:   entryBytes(t, clk.Now(), payload),
		FetchedAt: clk.Now(),
		ExpiresAt: clk.Now().Add(180 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Redis 读直接报错（模拟连接失败 / 熔断且未启用内存降级）。
	cache.failGet = true

	snap, err := s.CacheGet(ctx, user, DataTypeCourse, false)
	if err != nil {
		t.Fatalf("Redis 故障时应由 L2 兜底，实际仍报错：%v", err)
	}
	if string(snap.Payload) != payload {
		t.Fatalf("payload 不符：%s", snap.Payload)
	}
}

// Redis 报错且 L2 也没数据 → 才把原始错误抛上去（不掩盖真实故障）。
func TestPersist_RedisErrorWithoutL2StillFails(t *testing.T) {
	s, _, cache, _ := newPersistTestService(t)
	cache.failGet = true

	if _, err := s.CacheGet(context.Background(), "u1", DataTypeCourse, false); err == nil {
		t.Fatal("两边都不可用时应返回错误，而不是假装 miss")
	}
}

// Redis 写失败时，回传仍应成功——数据已落 L2，下次读能恢复。
//
// 早先的实现是「先写 Redis，失败就 return」，等于 Redis 一抖用户就白跑
// 一趟教务。现在改成先落 L2 再写 Redis。
func TestPersist_RedisSetFailureStillSucceeds(t *testing.T) {
	s, _, cache, p := newPersistTestService(t)
	validator, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("构造 schema 校验器失败：%v", err)
	}
	s.schema = validator
	user := "202502204"
	ctx := context.Background()

	// Redis 写失败。
	cache.failSet = true

	body := `{"payload":[{"courseName":"Redis写失败也要存住"}],"success":true,"schemaVersion":1}`
	if _, err := s.CacheSubmit(ctx, user, DataTypeCourse, []byte(body)); err != nil {
		t.Fatalf("Redis 写失败不应让回传失败（数据已落 L2）：%v", err)
	}

	// 关键：数据确实在 L2 里，否则这次回传彻底丢了。
	rec, err := p.Load(ctx, user, DataTypeCourse)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil {
		t.Fatal("Redis 写失败时数据应落进 L2")
	}

	// Redis 仍不可用时，读应能从 L2 兜底。
	snap, err := s.CacheGet(ctx, user, DataTypeCourse, false)
	if err != nil {
		t.Fatalf("应从 L2 读到：%v", err)
	}
	if string(snap.Payload) != `[{"courseName":"Redis写失败也要存住"}]` {
		t.Fatalf("内容不符：%s", snap.Payload)
	}
}
