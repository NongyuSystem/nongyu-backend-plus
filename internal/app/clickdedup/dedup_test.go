package clickdedup

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeAcquirer struct {
	seen map[string]bool
	err  error
}

func (f *fakeAcquirer) TryAcquire(_ context.Context, key string, _ time.Duration) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	if f.seen[key] {
		return false, nil
	}
	f.seen[key] = true
	return true, nil
}

func TestDedup_MemoryWindow(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	d := New(nil, func() time.Time { return now })

	if !d.AllowClick(context.Background(), "post:click:1:42", 10*time.Minute) {
		t.Fatal("首次点击应放行")
	}
	if d.AllowClick(context.Background(), "post:click:1:42", 10*time.Minute) {
		t.Fatal("10 分钟内重复点击应拦截")
	}
	now = now.Add(11 * time.Minute)
	if !d.AllowClick(context.Background(), "post:click:1:42", 10*time.Minute) {
		t.Fatal("过 TTL 后应再次放行")
	}
}

func TestDedup_UsesAcquirerAndFallsBackOnError(t *testing.T) {
	acq := &fakeAcquirer{seen: map[string]bool{}}
	d := New(acq, nil)
	if !d.AllowClick(context.Background(), "k1", time.Minute) {
		t.Fatal("Acquirer 首次应放行")
	}
	if d.AllowClick(context.Background(), "k1", time.Minute) {
		t.Fatal("Acquirer 重复应拦截")
	}

	// 模拟 Redis 故障，降级内存去重
	acq.err = errors.New("redis down")
	if !d.AllowClick(context.Background(), "k2", time.Minute) {
		t.Fatal("降级内存首次应放行")
	}
	if d.AllowClick(context.Background(), "k2", time.Minute) {
		t.Fatal("降级内存重复应拦截")
	}
}
