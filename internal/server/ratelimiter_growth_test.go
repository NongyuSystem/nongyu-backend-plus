package server

// 限流器内存增长问题的回归测试。
//
// ## 缺陷历史
//
// 未认证请求按客户端 IP 计数，而 `hits` map 的 key 一旦出现就永不删除。
// 任何扫描器扫一遍、或 IPv6 客户端换个前缀，都会永久留下一个
// map 条目 + 一个 []time.Time —— 无上限增长，最终 OOM。
//
// 这条路径完全对外可达（/identity/login 等免认证路径），不需要认证。
//
// 本测试锁住「过期 key 会被清掉」。

import (
	"testing"
	"time"
)

// 大量一次性 key 遍历后，map 不应无限增长。
func TestRateLimiter_SweepsExpiredKeys(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &mutableClock{t: now}
	// window 设很短，让 key 迅速过期。
	l := NewRateLimiter(clk, 100, time.Second)

	// 模拟「扫描器扫了一大堆 IP」：每次一个新 key。
	for i := 0; i < rateLimitSweepEvery*3; i++ {
		l.Allow("ip:10.0.0." + itoa(i))
	}

	// 时间推进到所有记录都过期。
	clk.t = now.Add(time.Hour)

	// 再触发一轮清扫。
	for i := 0; i < rateLimitSweepEvery; i++ {
		l.Allow("ip:10.0.1." + itoa(i))
	}

	l.mu.Lock()
	n := len(l.hits)
	l.mu.Unlock()

	// 清扫后应只剩最近这批 key，而不是「历史全部 key 累积」。
	// 给一个宽松上限：允许最近 512 次调用留下的 key 存在。
	if n > rateLimitSweepEvery*2 {
		t.Fatalf("过期 key 未被清理，map 仍有 %d 条（上限约 %d）——这是 OOM 风险",
			n, rateLimitSweepEvery*2)
	}
}

// 限流行为本身不能被清扫逻辑破坏。
func TestRateLimiter_StillEnforcesLimit(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &mutableClock{t: now}
	l := NewRateLimiter(clk, 3, time.Minute)

	for i := 0; i < 3; i++ {
		if !l.Allow("user-1") {
			t.Fatalf("第 %d 次应放行", i+1)
		}
	}
	if l.Allow("user-1") {
		t.Fatal("超过阈值应被拒绝")
	}

	// 窗口滑过后应重新放行。
	clk.t = now.Add(2 * time.Minute)
	if !l.Allow("user-1") {
		t.Fatal("窗口过期后应重新放行")
	}
}

// 不同 key 之间互不影响。
func TestRateLimiter_IndependentKeys(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := &mutableClock{t: now}
	l := NewRateLimiter(clk, 2, time.Minute)

	l.Allow("a")
	l.Allow("a")
	if l.Allow("a") {
		t.Fatal("a 应被限流")
	}
	// b 不应受影响。
	if !l.Allow("b") {
		t.Fatal("b 不该被 a 的计数影响")
	}
}

// mutableClock 是可变时钟，用于推进时间。
type mutableClock struct{ t time.Time }

func (c *mutableClock) Now() time.Time { return c.t }

// itoa 避免为一个测试引入 strconv。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [12]byte
	p := len(buf)
	for i > 0 {
		p--
		buf[p] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[p:])
}
