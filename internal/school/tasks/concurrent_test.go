package tasks

// lastPushAt 并发安全的回归测试。
//
// 这是一个**会导致进程崩溃**的缺陷的历史：
// Service.lastPushAt 是进程级单例上的共享 map，而 PushNewTasks 在 HTTP
// 请求路径上被并发调用。Go 的 map 并发读写是 runtime throw
// （fatal error: concurrent map writes），不是 panic——gin.Recovery()
// 拦不住，整个进程直接退出，所有在线连接断开。
//
// 本测试必须在 -race 下运行才有意义：
//     go test -race ./internal/school/tasks/ -run Concurrent
// 不加 -race 时，普通构建可能不报错（取决于调度），所以 race detector
// 是这类缺陷唯一的可靠发现手段。

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakePushSender 立即成功，不发网络请求。
//
// 用假的而不是真实 FCM：本测试要压的是 map 的并发访问，
// 不该被网络延迟拖长或被外部依赖搞成 flaky。
type fakePushSender struct{}

func (fakePushSender) Send(_ context.Context, _ Device, _ Notification) error { return nil }

// newConcurrencySvc 造一个用 MemoryStore + 假推送的 Service。
//
// 用真实 MemoryStore 而不是手写 stub：Store 接口有十来个方法，
// 内嵌接口的 stub 一旦漏实现某个方法会在运行期变成 nil 调用，
// 让测试失败原因变得难以理解。MemoryStore 本来就是给测试用的。
func newConcurrencySvc(t *testing.T, now time.Time) *Service {
	t.Helper()
	store := NewMemoryStore()
	svc := New(store)
	svc.push = fakePushSender{}
	svc.pushLoc = time.UTC
	svc.now = func() time.Time { return now }
	return svc
}

// registerDevice 给指定用户注册一台设备。
//
// **必须每个被测 userID 都注册**：PushNewTasks 在 len(devices)==0 时
// 提前 return，压根走不到写 lastPushAt 的分支。曾经因为只注册了
// UserID:0 的设备，导致 50 个用户的测试全部读到空设备列表而「验证通过」
// ——那种假绿色比不测更危险。
func registerDevice(t *testing.T, svc *Service, userID int64) {
	t.Helper()
	store, ok := svc.store.(*MemoryStore)
	if !ok {
		t.Fatalf("测试要求 MemoryStore，实际 %T", svc.store)
	}
	if err := store.UpsertDevice(context.Background(), Device{
		UserID: userID, DeviceID: "dev-" + fmt.Sprint(userID),
		Token: "tok-" + fmt.Sprint(userID), Platform: "android", Enabled: true,
	}); err != nil {
		t.Fatalf("注册设备失败：%v", err)
	}
}

// 两个 goroutine 并发调 PushNewTasks，验证不再崩。
//
// 修复前这里会 fatal error: concurrent map writes（进程级崩溃，
// 测试进程直接死掉而不是报 FAIL）。
func TestPushNewTasks_ConcurrentDifferentUsers(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	svc := newConcurrencySvc(t, now)

	dl := now.Add(48 * time.Hour)
	item := Item{
		TaskKey: "c1:t1", ClassID: "c1", TaskID: "t1",
		CourseName: "高等数学", TaskName: "作业1",
		Deadline: &dl, Status: "未提交",
	}
	// 每个并发用户都要有设备，否则走到 len(devices)==0 提前返回。
	for i := 1; i <= 50; i++ {
		registerDevice(t, svc, int64(i))
	}

	var wg sync.WaitGroup
	// 并发写不同 userID：这是 TMap 写路径。
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(uid int64) {
			defer wg.Done()
			svc.PushNewTasks(context.Background(), uid, []Item{item})
		}(int64(i + 1))
	}
	wg.Wait()

	// 并发验证结果：50 个用户都应被记下时间戳。
	svc.pushMu.Lock()
	n := len(svc.lastPushAt)
	svc.pushMu.Unlock()
	if n != 50 {
		t.Fatalf("应记录 50 个用户，实际 %d", n)
	}
}

// 同一用户并发调：读写同一 key，这是最容易命中竞态的场景
// （真实业务里就是「同一学生的手机和平板同时 sync」）。
func TestPushNewTasks_ConcurrentSameUser(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	svc := newConcurrencySvc(t, now)

	dl := now.Add(48 * time.Hour)
	item := Item{
		TaskKey: "c2:t2", ClassID: "c2", TaskID: "t2",
		CourseName: "线性代数", TaskName: "实验报告",
		Deadline: &dl, Status: "未提交",
	}
	registerDevice(t, svc, 1001)

	const workers = 30
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // 同时起跑，最大化重叠
			svc.PushNewTasks(context.Background(), 1001, []Item{item})
		}()
	}
	close(start)
	wg.Wait()

	svc.pushMu.Lock()
	rec, ok := svc.lastPushAt[1001]
	svc.pushMu.Unlock()
	if !ok {
		t.Fatal("同一用户的时间戳应被记录")
	}
	if !rec.Equal(now) {
		t.Fatalf("时间戳应为 %v，实际 %v", now, rec)
	}
}

// 读写混合：一边查节流一边写新用户。
func TestPushNewTasks_MixedReadWrite(t *testing.T) {
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	svc := newConcurrencySvc(t, base)
	for i := 1; i <= 20; i++ {
		registerDevice(t, svc, int64(i))
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		// 写者。
		go func(uid int64) {
			defer wg.Done()
			svc.now = func() time.Time { return base }
			dl := base.Add(24 * time.Hour)
			svc.PushNewTasks(context.Background(), uid, []Item{{
				TaskKey: fmt.Sprintf("c:t%d", uid), ClassID: "c",
				TaskID:     fmt.Sprintf("t%d", uid),
				CourseName: "物理", TaskName: "任务", Deadline: &dl, Status: "未提交",
			}})
		}(int64(i + 1))
		// 读者。
		go func(uid int64) {
			defer wg.Done()
			dl := base.Add(24 * time.Hour)
			_ = svc.PushNewTasks(context.Background(), uid, []Item{{
				TaskKey: fmt.Sprintf("c:t%d", uid), ClassID: "c",
				TaskID:     fmt.Sprintf("t%d", uid),
				CourseName: "物理", TaskName: "任务", Deadline: &dl, Status: "未提交",
			}})
		}(int64(i + 1))
	}
	wg.Wait()
}
