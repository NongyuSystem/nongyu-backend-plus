package server

// 会话缓存接入的守护测试。
//
// ## 为什么要专门测这个
//
// 给鉴权路径加缓存是吞吐优化，但**缓存与吊销是一对天敌**：
// 一旦缓存让「已吊销的会话」看起来还有效，用户点了「退出登录」
// 或者在管理端「踢下线」之后仍然能继续用——那是安全事故，
// 而优化带来的收益远小于这个风险。
//
// 本文件锁三件事：
//   1. 缓存命中时用它（真的省了 PG 查询）；
//   2. 缓存未命中时回落 PG（不能因为缓存没数据就判定会话无效）；
//   3. **吊销后再查，仍然是被拒绝**（不会复活）。

import (
	"context"
	"errors"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/model"
)

// fakeSessionCache 是带「吊销标记」语义的缓存替身。
//
// 模仿 RedisSessionCache 的关键行为：MarkRevoked 不删 key，
// 而是写一条 revoked 状态的记录——这样缓存命中拿到的也是「已吊销」。
type fakeSessionCache struct {
	data      map[string]*model.Session
	gets      int
	injectErr error
}

func newFakeSessionCache() *fakeSessionCache {
	return &fakeSessionCache{data: map[string]*model.Session{}}
}

func (f *fakeSessionCache) CachedSession(_ context.Context, id string) (*model.Session, error) {
	f.gets++
	if f.injectErr != nil {
		return nil, f.injectErr
	}
	s, ok := f.data[id]
	if !ok {
		return nil, nil // 未命中
	}
	cp := *s
	return &cp, nil
}

// put 放一条有效会话进缓存。
func (f *fakeSessionCache) put(s model.Session) {
	cp := s
	f.data[s.ID] = &cp
}

// revoke 在缓存里打吊销标记（模拟 MarkRevoked：不删 key，改写状态）。
func (f *fakeSessionCache) revoke(id string, at time.Time) {
	if s, ok := f.data[id]; ok {
		t := at
		s.RevokedAt = &t
	}
}

// fakeSessionStore 是 PG 侧替身，记录被调了几次。
//
// 内嵌 platform.SessionStore 接口只覆盖用到的方法：真实接口有十几个方法，
// 逐个实现会让测试代码被无关方法淹没，且接口一改测试就编译失败。
// 内嵌接口未覆盖的方法调用会 nil panic——但这些测试只调 SessionByID，
// 所以是安全的，也正好能暴露「意外调到别的方法」。
type fakeSessionStore struct {
	platform.SessionStore
	sessions map[string]model.Session
	lookups  int
}

func (f *fakeSessionStore) SessionByID(_ context.Context, id string) (model.Session, error) {
	f.lookups++
	s, ok := f.sessions[id]
	if !ok {
		return model.Session{}, platform.ErrNotFound
	}
	return s, nil
}

// fakeUserRepo 返回一个活跃用户。
//
// 同样内嵌接口：只实现 ByID，其余方法用不到。
type fakeUserRepo struct {
	platform.UserRepo
}

func (fakeUserRepo) ByID(_ context.Context, id int64) (model.User, error) {
	return model.User{ID: id, Status: model.UserActive, Role: model.RoleUser}, nil
}

// —— 测试 ——

// 缓存命中时不应回落 PG。
func TestResolveSession_UsesCache(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &testClock{t: now}

	sess := model.Session{
		ID: "s1", UserID: 7, Scope: model.ScopeApp,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	cache := newFakeSessionCache()
	cache.put(sess)
	store := &fakeSessionStore{sessions: map[string]model.Session{}} // PG 里故意没有

	r := NewSessionStoreResolver(store, fakeUserRepo{}, clk).WithSessionCache(cache)
	info, err := r.ResolveSession(context.Background(), "s1")
	if err != nil {
		t.Fatalf("缓存命中应成功：%v", err)
	}
	if info.UserID != 7 {
		t.Fatalf("应解析出 userID=7，实际 %d", info.UserID)
	}
	if store.lookups != 0 {
		t.Fatalf("缓存命中不该查 PG，实际查了 %d 次", store.lookups)
	}
}

// 缓存未命中时回落 PG（不能因为缓存没数据就判无效）。
func TestResolveSession_FallsBackToPG(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &testClock{t: now}

	sess := model.Session{
		ID: "s2", UserID: 8, Scope: model.ScopeApp,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	cache := newFakeSessionCache() // 缓存空
	store := &fakeSessionStore{sessions: map[string]model.Session{"s2": sess}}

	r := NewSessionStoreResolver(store, fakeUserRepo{}, clk).WithSessionCache(cache)
	info, err := r.ResolveSession(context.Background(), "s2")
	if err != nil {
		t.Fatalf("未命中应回落 PG 并成功：%v", err)
	}
	if info.UserID != 8 {
		t.Fatalf("应解析出 userID=8，实际 %d", info.UserID)
	}
	if store.lookups != 1 {
		t.Fatalf("未命中应查 PG 一次，实际 %d 次", store.lookups)
	}
}

// **关键**：吊销后即使缓存里还有这条记录，也必须被拒绝。
//
// 这是加缓存最大的风险点。RedisSessionCache.MarkRevoked 的语义是
// 「不删 key，写吊销标记」，所以缓存命中拿到的是 RevokedAt 非零的会话，
// Active() 会返回 false。
func TestResolveSession_RevokedInCacheStillRejected(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &testClock{t: now}

	sess := model.Session{
		ID: "s3", UserID: 9, Scope: model.ScopeApp,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	cache := newFakeSessionCache()
	cache.put(sess)
	// 吊销（在缓存里打标记）。
	cache.revoke("s3", now)

	store := &fakeSessionStore{sessions: map[string]model.Session{"s3": sess}}

	r := NewSessionStoreResolver(store, fakeUserRepo{}, clk).WithSessionCache(cache)
	_, err := r.ResolveSession(context.Background(), "s3")
	if !errors.Is(err, ErrSessionInactive) {
		t.Fatalf("已吊销的会话必须被拒绝，实际 err=%v", err)
	}
}

// 缓存故障（Redis 挂了）时回落 PG，不把缓存故障放大成全站无法鉴权。
func TestResolveSession_CacheErrorFallsBack(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &testClock{t: now}

	sess := model.Session{
		ID: "s4", UserID: 10, Scope: model.ScopeApp,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	cache := newFakeSessionCache()
	cache.injectErr = errors.New("redis down")
	store := &fakeSessionStore{sessions: map[string]model.Session{"s4": sess}}

	r := NewSessionStoreResolver(store, fakeUserRepo{}, clk).WithSessionCache(cache)
	info, err := r.ResolveSession(context.Background(), "s4")
	if err != nil {
		t.Fatalf("缓存故障应回落 PG 并成功，实际 err=%v", err)
	}
	if info.UserID != 10 {
		t.Fatalf("应解析出 userID=10，实际 %d", info.UserID)
	}
}

// 不注入缓存时行为与之前完全一致（每请求都查 PG）。
func TestResolveSession_NoCacheBehaviorUnchanged(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &testClock{t: now}

	sess := model.Session{
		ID: "s5", UserID: 11, Scope: model.ScopeApp,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	store := &fakeSessionStore{sessions: map[string]model.Session{"s5": sess}}

	r := NewSessionStoreResolver(store, fakeUserRepo{}, clk) // 不注入缓存
	if _, err := r.ResolveSession(context.Background(), "s5"); err != nil {
		t.Fatalf("应成功：%v", err)
	}
	if store.lookups != 1 {
		t.Fatalf("无缓存时应查 PG 一次，实际 %d 次", store.lookups)
	}
}

// testClock 是固定时钟。
type testClock struct{ t time.Time }

func (c *testClock) Now() time.Time { return c.t }
