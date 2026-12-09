package tasks

// 推送（P3）的测试。
//
// 重点不在「能不能发出去」（Noop 永远成功），而在三条**安全与打扰**约束：
//   1. 同一 token 换账号必须改绑，旧账号不能继续收到推送；
//   2. 登出必须禁用令牌，否则推送成为信息泄漏渠道；
//   3. 深夜静默与 5 分钟节流必须真的生效，否则用户会关掉通知权限。

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ── 设备校验 ────────────────────────────────────────────────

func TestValidateDeviceAndroid(t *testing.T) {
	d, err := ValidateDevice(Device{
		UserID: 1, Platform: "ANDROID", Token: "  fcm-token-abcdefghijklmnop  ",
	})
	if err != nil {
		t.Fatalf("合法 Android 设备不该报错：%v", err)
	}
	if d.Platform != PlatformAndroid {
		t.Fatalf("platform 应规范化为小写，实际 %q", d.Platform)
	}
	if d.Token != "fcm-token-abcdefghijklmnop" {
		t.Fatalf("token 应去首尾空白，实际 %q", d.Token)
	}
	if d.APNSEnv != "" {
		t.Fatalf("Android 不该有 apnsEnv，实际 %q", d.APNSEnv)
	}
}

// TestValidateDeviceIOSRequiresEnv 是 iOS 的硬约束。
//
// 少了 apnsEnv，sandbox 的 token 会被发到 prod 端点，表现为
// 「推送发出去了但用户永远收不到」——这类问题极难排查，必须在入口拦住。
func TestValidateDeviceIOSRequiresEnv(t *testing.T) {
	_, err := ValidateDevice(Device{
		UserID: 1, Platform: PlatformIOS, Token: "0123456789abcdef0123456789abcdef",
	})
	if err == nil {
		t.Fatal("iOS 设备缺 apnsEnv 必须报错")
	}
	if !errors.Is(err, ErrInvalidDevice) {
		t.Fatalf("应返回 ErrInvalidDevice，实际 %v", err)
	}
}

func TestValidateDeviceIOSBadEnv(t *testing.T) {
	_, err := ValidateDevice(Device{
		UserID: 1, Platform: PlatformIOS, Token: "0123456789abcdef0123456789abcdef",
		APNSEnv: "production", // 拼错
	})
	if err == nil {
		t.Fatal("非法 apnsEnv 必须报错")
	}
}

func TestValidateDeviceBadPlatform(t *testing.T) {
	_, err := ValidateDevice(Device{UserID: 1, Platform: "windows", Token: "0123456789abcdef"})
	if err == nil {
		t.Fatal("不支持的平台必须报错")
	}
}

func TestValidateDeviceEmptyToken(t *testing.T) {
	_, err := ValidateDevice(Device{UserID: 1, Platform: PlatformAndroid, Token: "   "})
	if err == nil {
		t.Fatal("空 token 必须报错")
	}
}

func TestValidateDeviceShortToken(t *testing.T) {
	_, err := ValidateDevice(Device{UserID: 1, Platform: PlatformAndroid, Token: "short"})
	if err == nil {
		t.Fatal("过短 token 必须报错")
	}
}

// ── ★ 安全红线：token 改绑 ─────────────────────────────────

// TestDeviceTokenRebindsOnAccountSwitch 是最重要的安全测试。
//
// 同一台手机：用户 A 登录并注册 token → A 登出 → B 登录并注册**同一个** token。
// 之后 A 不能再收到推送，否则 B 的作业会推到 A 的手机上。
func TestDeviceTokenRebindsOnAccountSwitch(t *testing.T) {
	svc, store, _ := newTestService(t)
	ctx := context.Background()
	const tok = "shared-device-token-0123456789"

	// A 注册
	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 111, Platform: PlatformAndroid, Token: tok, DeviceID: "phone-1",
	}); err != nil {
		t.Fatalf("A 注册失败：%v", err)
	}
	if devs, _ := store.ListDevices(ctx, 111); len(devs) != 1 {
		t.Fatalf("A 应有 1 台设备，实际 %d", len(devs))
	}

	// B 用同一个 token 注册（换账号）
	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 222, Platform: PlatformAndroid, Token: tok, DeviceID: "phone-1",
	}); err != nil {
		t.Fatalf("B 注册失败：%v", err)
	}

	// 关键断言：A 名下不再有任何设备
	if devs, _ := store.ListDevices(ctx, 111); len(devs) != 0 {
		t.Fatalf("换账号后 A 不该还有设备，实际 %d 台", len(devs))
	}
	// B 名下有 1 台
	if devs, _ := store.ListDevices(ctx, 222); len(devs) != 1 {
		t.Fatalf("B 应有 1 台设备，实际 %d", len(devs))
	}
}

// ── ★ 安全红线：登出禁用 ───────────────────────────────────

func TestUnregisterDeviceDisablesToken(t *testing.T) {
	svc, store, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 1, Platform: PlatformAndroid, Token: "tok-abcdefghijklmnop", DeviceID: "phone-1",
	}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}

	n, err := svc.UnregisterDevice(ctx, 1, "phone-1")
	if err != nil {
		t.Fatalf("注销失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("应禁用 1 台，实际 %d", n)
	}

	// 禁用后列表里看不到
	if devs, _ := store.ListDevices(ctx, 1); len(devs) != 0 {
		t.Fatalf("禁用后不该再出现在可用列表，实际 %d", len(devs))
	}
}

// TestUnregisterOnlyAffectsOwnDevice 验证只禁用指定 deviceId。
func TestUnregisterOnlyAffectsOwnDevice(t *testing.T) {
	svc, store, _ := newTestService(t)
	ctx := context.Background()

	for _, d := range []struct{ tok, dev string }{
		{"tok-phone1-abcdefghijkl", "phone-1"},
		{"tok-phone2-abcdefghijkl", "phone-2"},
	} {
		if _, err := svc.RegisterDevice(ctx, Device{
			UserID: 1, Platform: PlatformAndroid, Token: d.tok, DeviceID: d.dev,
		}); err != nil {
			t.Fatalf("注册 %s 失败：%v", d.dev, err)
		}
	}

	if _, err := svc.UnregisterDevice(ctx, 1, "phone-1"); err != nil {
		t.Fatalf("注销失败：%v", err)
	}

	devs, _ := store.ListDevices(ctx, 1)
	if len(devs) != 1 || devs[0].DeviceID != "phone-2" {
		t.Fatalf("应只剩 phone-2，实际 %+v", devs)
	}
}

// TestUnregisterOtherUserDeviceIsNoop 验证不能禁用别人的设备。
func TestUnregisterOtherUserDeviceIsNoop(t *testing.T) {
	svc, store, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 111, Platform: PlatformAndroid, Token: "tok-victim-abcdefghijkl", DeviceID: "phone-1",
	}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}
	// 用户 222 试图禁用 111 的设备
	n, err := svc.UnregisterDevice(ctx, 222, "phone-1")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if n != 0 {
		t.Fatalf("不该影响别人的设备，实际禁用 %d", n)
	}
	if devs, _ := store.ListDevices(ctx, 111); len(devs) != 1 {
		t.Fatal("受害者的设备被禁用了")
	}
}

// ── 推送时机 ────────────────────────────────────────────────

// TestShouldPushDismissed 验证已忽略的任务不推。
func TestShouldPushDismissed(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if ShouldPush(Item{DismissedAt: &now, Deadline: &now}, now, nil, time.UTC) {
		t.Fatal("已忽略的任务不该推")
	}
}

// TestShouldPushNightSilence 验证深夜静默（无临期任务时）。
func TestShouldPushNightSilence(t *testing.T) {
	loc := time.UTC
	// 23:30 本地时间
	now := time.Date(2026, 12, 9, 23, 30, 0, 0, loc)
	farDeadline := now.Add(72 * time.Hour)
	if ShouldPush(Item{Deadline: &farDeadline}, now, nil, loc) {
		t.Fatal("深夜且非临期不该推")
	}
	// 07:59 也算深夜
	early := time.Date(2026, 12, 9, 7, 59, 0, 0, loc)
	if ShouldPush(Item{Deadline: &farDeadline}, early, nil, loc) {
		t.Fatal("清晨 8 点前不该推")
	}
}

// TestShouldPushNightButUrgent 验证临期时深夜也推。
//
// 临期必须破例：否则用户睡醒时任务已经过期了。
func TestShouldPushNightButUrgent(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 9, 23, 30, 0, 0, loc)
	soon := now.Add(6 * time.Hour) // 6 小时后截止，在 24h 内
	if !ShouldPush(Item{Deadline: &soon}, now, nil, loc) {
		t.Fatal("24h 内截止的任务即使深夜也该推")
	}
}

// TestShouldPushDaytimeOK 验证白天正常推送。
func TestShouldPushDaytimeOK(t *testing.T) {
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	if !ShouldPush(Item{}, now, nil, time.UTC) {
		t.Fatal("白天应可推送")
	}
}

// TestShouldPushThrottle 验证 5 分钟节流。
func TestShouldPushThrottle(t *testing.T) {
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Minute)
	if ShouldPush(Item{}, now, &recent, time.UTC) {
		t.Fatal("2 分钟前刚推过，应被节流")
	}
	old := now.Add(-10 * time.Minute)
	if !ShouldPush(Item{}, now, &old, time.UTC) {
		t.Fatal("10 分钟前推过，应允许再次推送")
	}
}

// ── 通知内容 ────────────────────────────────────────────────

// TestBuildNotificationSummary 验证汇总成一条而不是每条一个。
func TestBuildNotificationSummary(t *testing.T) {
	d := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	items := []Item{
		{TaskKey: "c1:1", CourseName: "人工智能导论", TaskName: "实验报告汇总", Deadline: &d},
		{TaskKey: "c2:1", CourseName: "数据结构", TaskName: "习题1", Deadline: &d},
	}
	n := BuildNewTaskNotification(items)
	if n.Title != "有 2 个新任务待完成" {
		t.Fatalf("标题不对：%q", n.Title)
	}
	if n.CollapseKey != "task_board" {
		t.Fatalf("应设置合并键，避免通知栏刷屏")
	}
	if n.Badge != 2 {
		t.Fatalf("角标应为 2，实际 %d", n.Badge)
	}
	// 多条时不带具体 taskKey（让客户端拉列表）
	if _, ok := n.Data["taskKey"]; ok {
		t.Fatal("多条通知不该带单个 taskKey")
	}
}

// TestBuildNotificationSingle 验证单条时带 taskKey 便于深链。
func TestBuildNotificationSingle(t *testing.T) {
	d := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	n := BuildNewTaskNotification([]Item{
		{TaskKey: "c1:1", CourseName: "课", TaskName: "作业", Deadline: &d},
	})
	if n.Data["taskKey"] != "c1:1" {
		t.Fatalf("单条应带 taskKey，实际 %v", n.Data)
	}
	if n.Badge != 1 {
		t.Fatalf("角标应为 1，实际 %d", n.Badge)
	}
}

// TestBuildNotificationPicksEarliest 验证正文挑最近截止的那条。
func TestBuildNotificationPicksEarliest(t *testing.T) {
	late := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	early := time.Date(2026, 12, 10, 23, 59, 0, 0, time.UTC)
	n := BuildNewTaskNotification([]Item{
		{TaskKey: "c1:1", CourseName: "课A", TaskName: "晚", Deadline: &late},
		{TaskKey: "c2:1", CourseName: "课B", TaskName: "早", Deadline: &early},
	})
	if !contains(n.Body, "课B") {
		t.Fatalf("正文应挑最近截止的，实际 %q", n.Body)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// ── 端到端：同步触发推送 ───────────────────────────────────

// recordingSender 记录被推了什么，便于断言。
type recordingSender struct {
	sent []Notification
	fail bool
}

func (r *recordingSender) Send(_ context.Context, _ Device, n Notification) error {
	if r.fail {
		return errors.New("boom")
	}
	r.sent = append(r.sent, n)
	return nil
}

// TestSyncTriggersPushOnNewTask 验证有新任务时真的推了。
func TestSyncTriggersPushOnNewTask(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC) // 白天，不触发静默
	sender := &recordingSender{}
	svc := New(store).WithClock(func() time.Time { return now }).WithPush(sender, time.UTC)
	ctx := context.Background()

	// 先注册设备
	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 1, Platform: PlatformAndroid, Token: "tok-abcdefghijklmnop",
	}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}

	res, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()})
	if err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if res.Push.Sent != 1 {
		t.Fatalf("应推送 1 台设备，实际 %d（reasons=%v）", res.Push.Sent, res.Push.Reasons)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sender 应收到 1 条，实际 %d", len(sender.sent))
	}
	if sender.sent[0].Title == "" {
		t.Fatal("通知标题不该为空")
	}
}

// TestSyncNoPushWithoutDevice 验证没设备时不推也不报错。
func TestSyncNoPushWithoutDevice(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	svc := New(store).WithClock(func() time.Time { return now }).WithPush(&recordingSender{}, time.UTC)

	res, err := svc.Sync(context.Background(), SyncInput{UserID: 1, Courses: sampleCourses()})
	if err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if res.Push.Sent != 0 {
		t.Fatalf("没设备时不该推，实际 %d", res.Push.Sent)
	}
}

// TestSyncPushFailureDoesNotFailSync 是「推送是旁路」的红线测试。
//
// 推送发不出去绝不能让一次成功的同步变成失败——
// 否则客户端会把数据反复重传，而问题其实在推送通道。
func TestSyncPushFailureDoesNotFailSync(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	svc := New(store).WithClock(func() time.Time { return now }).
		WithPush(&recordingSender{fail: true}, time.UTC)
	ctx := context.Background()

	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 1, Platform: PlatformAndroid, Token: "tok-abcdefghijklmnop",
	}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}

	res, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()})
	if err != nil {
		t.Fatalf("推送失败不该让 Sync 报错：%v", err)
	}
	if res.Added != 1 {
		t.Fatalf("同步本身应成功，added=%d", res.Added)
	}
	if res.Push.Failed != 1 {
		t.Fatalf("应记录 1 次失败，实际 %d", res.Push.Failed)
	}
}

// TestSyncThrottlesSecondPush 验证同一批不重复推。
func TestSyncThrottlesSecondPush(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	sender := &recordingSender{}
	svc := New(store).WithClock(func() time.Time { return now }).WithPush(sender, time.UTC)
	ctx := context.Background()

	if _, err := svc.RegisterDevice(ctx, Device{
		UserID: 1, Platform: PlatformAndroid, Token: "tok-abcdefghijklmnop",
	}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}

	// 第一次：新任务 → 推
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("首次 Sync 失败：%v", err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("首次应推 1 条，实际 %d", len(sender.sent))
	}

	// 第二次：又来一个新任务，但距上次不足 5 分钟 → 被节流
	more := sampleCourses()
	more[0].ClassID = "300529212" // 换门课，制造新任务
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: more}); err != nil {
		t.Fatalf("二次 Sync 失败：%v", err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("5 分钟内不该重复推，实际累计 %d 条", len(sender.sent))
	}
}

// TestNoopSenderDoesNotError 验证默认实现永不失败。
func TestNoopSenderDoesNotError(t *testing.T) {
	var got string
	s := NoopSender{Logf: func(f string, a ...any) { got = "called" }}
	if err := s.Send(context.Background(), Device{UserID: 1}, Notification{Title: "t"}); err != nil {
		t.Fatalf("NoopSender 不该报错：%v", err)
	}
	if got != "called" {
		t.Fatal("Logf 应被调用")
	}
}
