package jiaowu

// 出站限流的守护测试。
//
// 这不是普通的功能测试：它守的是「不被学校封」这条不可逆风险。
// 限流一旦失效（比如滑动窗口算错、Stats 污染计数），后果是账号被封，
// 没有自助补救手段。

import (
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// fakeClock / newFakeClock 已在 cache_test.go 定义（同包共享），这里复用。

func newLimiter(t *testing.T, perUser, perUserWin, global, globalWin int) (*OutboundLimiter, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	l := NewOutboundLimiter(LimiterOptions{
		Clock:         clk,
		PerUserLimit:  perUser,
		PerUserWindow: time.Duration(perUserWin) * time.Minute,
		GlobalLimit:   global,
		GlobalWindow:  time.Duration(globalWin) * time.Minute,
	})
	return l, clk
}

func TestOutbound_PerUserLimit(t *testing.T) {
	l, clk := newLimiter(t, 3, 60, 1000, 1)

	// 前 3 次放行。
	for i := 0; i < 3; i++ {
		if d := l.Allow("202502204"); !d.Allowed {
			t.Fatalf("第 %d 次应放行，实际拒绝：%s", i+1, d.Reason)
		}
	}
	// 第 4 次必须拒。
	d := l.Allow("202502204")
	if d.Allowed {
		t.Fatal("超过单学号限额后应拒绝")
	}
	if d.Reason != OutboundUserLimited {
		t.Fatalf("拒绝原因应为 %s，实际 %s", OutboundUserLimited, d.Reason)
	}
	if d.RetryAfter <= 0 {
		t.Fatalf("应给出重试等待时长，实际 %v", d.RetryAfter)
	}

	// 别的学号不受影响。
	if d := l.Allow("202502205"); !d.Allowed {
		t.Fatal("其他学号不应被这个学号的限额影响")
	}

	// 窗口过后恢复。
	clk.Advance(61 * time.Minute)
	if d := l.Allow("202502204"); !d.Allowed {
		t.Fatal("窗口滑过后应恢复放行")
	}
}

func TestOutbound_GlobalLimit(t *testing.T) {
	l, clk := newLimiter(t, 1000, 60, 5, 1)

	// 5 个不同学号各 1 次，用满全局额度。
	for i := 0; i < 5; i++ {
		key := "20250220" + string(rune('0'+i))
		if d := l.Allow(key); !d.Allowed {
			t.Fatalf("第 %d 个用户应放行，实际拒绝：%s", i+1, d.Reason)
		}
	}
	// 第 6 个（新学号）应被全局维度拒绝。
	d := l.Allow("202502299")
	if d.Allowed {
		t.Fatal("全局额度用尽后应拒绝")
	}
	if d.Reason != OutboundGlobalLimited {
		t.Fatalf("拒绝原因应为 %s，实际 %s", OutboundGlobalLimited, d.Reason)
	}

	clk.Advance(2 * time.Minute)
	if d := l.Allow("202502299"); !d.Allowed {
		t.Fatal("全局窗口滑过后应恢复放行")
	}
}

// 最紧的一条：Stats 不能修改计数。
//
// 早期实现里 Stats 复用了 pruneBefore（用 hits[:0] 就地压缩），
// 会改写底层数组、打乱真实计数。这条测试锁住它。
func TestOutbound_StatsDoesNotMutate(t *testing.T) {
	l, _ := newLimiter(t, 5, 60, 100, 1)

	l.Allow("a")
	l.Allow("a")
	l.Allow("b")

	u1, g1 := l.Stats()
	if u1 != 3 || g1 != 3 {
		t.Fatalf("初始统计应为 (3,3)，实际 (%d,%d)", u1, g1)
	}

	// 调多次 Stats，计数不能变。
	for i := 0; i < 5; i++ {
		u2, g2 := l.Stats()
		if u2 != u1 || g2 != g1 {
			t.Fatalf("Stats 第 %d 次调用后计数变了：(%d,%d) → (%d,%d)", i+1, u1, g1, u2, g2)
		}
	}

	// 再 Allow 一次，应还能用（计数没被 Stats 破坏）。
	if d := l.Allow("a"); !d.Allowed {
		t.Fatal("Stats 后限流判定不应受影响")
	}
}

func TestOutbound_ZeroValuesFallBackToDefaults(t *testing.T) {
	l := NewOutboundLimiter(LimiterOptions{Clock: platform.NewRealClock()})
	if l.perUserLimit != DefaultPerUserLimit {
		t.Fatalf("perUserLimit 应回落到默认 %d，实际 %d", DefaultPerUserLimit, l.perUserLimit)
	}
	if l.globalLimit != DefaultGlobalLimit {
		t.Fatalf("globalLimit 应回落到默认 %d，实际 %d", DefaultGlobalLimit, l.globalLimit)
	}
}

func TestOutbound_EmptyKeyStillCountsGlobal(t *testing.T) {
	l, _ := newLimiter(t, 1, 60, 2, 1)

	// 空 key 只计全局，不受单学号限额约束。
	if d := l.Allow(""); !d.Allowed {
		t.Fatal("空 key 首次应放行")
	}
	if d := l.Allow(""); !d.Allowed {
		t.Fatal("空 key 第二次应放行（单学号维度不参与计数）")
	}
	// 第三次撞全局限额。
	if d := l.Allow(""); d.Allowed {
		t.Fatal("空 key 也应受全局限额约束")
	}
}

// 退还配额：扣了但没实际出站时必须退，否则用户白掉一次机会。
func TestOutbound_RefundRestoresQuota(t *testing.T) {
	l, _ := newLimiter(t, 2, 60, 100, 1)

	// 用满 2 次。
	if d := l.Allow("u1"); !d.Allowed {
		t.Fatal("第 1 次应放行")
	}
	if d := l.Allow("u1"); !d.Allowed {
		t.Fatal("第 2 次应放行")
	}
	// 第 3 次被拒。
	if d := l.Allow("u1"); d.Allowed {
		t.Fatal("超过限额应拒绝")
	}

	// 退还一次后应恢复一次机会。
	l.Refund("u1")
	if d := l.Allow("u1"); !d.Allowed {
		t.Fatal("退还后应能再放行一次")
	}
	// 再退还也不该凭空多出额度（不能退成负数）。
	l.Refund("u1")
	l.Refund("u1")
	l.Refund("u1")
	u, g := l.Stats()
	if u < 0 || g < 0 {
		t.Fatalf("计数不应为负：(%d,%d)", u, g)
	}
	// 退到底后第一次 Allow 仍应放行（不是负额度）。
	if d := l.Allow("u1"); !d.Allowed {
		t.Fatal("退到底后不应出现负额度导致拒绝")
	}
}

// Service 未注入限流器时不应误拦（测试场景）。
func TestService_NilLimiterAllowsAll(t *testing.T) {
	s := &Service{}
	for i := 0; i < 100; i++ {
		if !s.allowOutbound(t.Context(), "202502204", "cache_miss") {
			t.Fatalf("未注入限流器时应一律放行，第 %d 次被拦", i+1)
		}
	}
	// refundOutbound 在 nil 时也不能 panic。
	s.refundOutbound("202502204")
}
