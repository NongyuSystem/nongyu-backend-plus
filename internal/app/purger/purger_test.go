package purger

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestRun_BatchesStopWhenUnderLimitAndExitsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	done := Run(ctx, 10*time.Millisecond, 5, 4, nil, func(_ context.Context, _ time.Time, limit int) (int, error) {
		n := calls.Add(1)
		if n == 1 {
			return limit, nil // 满批 → 继续下一批
		}
		if n == 2 {
			return 2, nil // 不满批 → 本轮结束
		}
		return 0, errors.New("db busy") // 后续周期失败不影响退出
	})

	deadline := time.After(500 * time.Millisecond)
	for calls.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("期望至少触发 2 次清理，实际 %d", calls.Load())
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ctx 取消后 purger 未退出")
	}
}
