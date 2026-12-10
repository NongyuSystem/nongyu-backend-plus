package tasks

// 推送（P3）：设备令牌模型、发送器抽象、以及默认的 Noop 实现。
//
// 分工：本文件只定义「推什么、怎么描述」；真实通道（APNs/FCM）在
// push_fcm.go / push_apns.go 里实现，装配层按配置决定是否启用。
//
// 为什么默认是 NoopSender 而不是直接上真实通道：
//   - P3 的目标是让「该死哪些推送」的全部逻辑跑通并被测试锁住；
//   - 证书/密钥属于部署环境的东西，不该成为开发与 CI 的前置条件。
// 拿到凭据后只需替换 sender 实现，业务判断一行不用改。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 平台枚举。与迁移里的 CHECK 约束保持一致。
const (
	PlatformIOS     = "ios"
	PlatformAndroid = "android"
)

// APNs 环境枚举。
const (
	APNSEnvSandbox = "sandbox"
	APNSEnvProd    = "prod"
)

// 推送相关的哨兵错误。
var (
	ErrInvalidDevice  = errors.New("tasks: 设备信息非法")
	ErrPushDisabled   = errors.New("tasks: 推送通道未启用")
	ErrPushNotAllowed = errors.New("tasks: 通知不在允许推送的时间窗内")
)

// Device 是一台可接收推送的设备。
type Device struct {
	ID       int64
	UserID   int64
	Platform string
	Token    string
	// APNSEnv 仅 iOS 有意义：sandbox 与 prod 的 token 互不通用。
	APNSEnv    string
	DeviceID   string
	Enabled    bool
	LastSeenAt time.Time
}

// ValidateDevice 校验并规范化设备信息。
//
// 校验口径：**脏数据要在入口挡住**，不能让「APNs 少个 apnsEnv」这种问题
// 在推送时才暴露——那时表现为「推送发出去了但用户收不到」，极难排查。
func ValidateDevice(d Device) (Device, error) {
	d.Platform = strings.ToLower(strings.TrimSpace(d.Platform))
	switch d.Platform {
	case PlatformIOS, PlatformAndroid:
	default:
		return Device{}, fmt.Errorf("%w：platform 只能是 ios 或 android，实际 %q",
			ErrInvalidDevice, d.Platform)
	}

	d.Token = strings.TrimSpace(d.Token)
	if d.Token == "" {
		return Device{}, fmt.Errorf("%w：缺少 token", ErrInvalidDevice)
	}
	// FCM token 通常 150+ 字符，APNs token 是 64 位 hex。
	// 这里只挡明显异常的长度，不做格式强校验（平台会轮换格式）。
	if len(d.Token) < 16 || len(d.Token) > 4096 {
		return Device{}, fmt.Errorf("%w：token 长度异常（%d）", ErrInvalidDevice, len(d.Token))
	}

	if d.Platform == PlatformIOS {
		d.APNSEnv = strings.ToLower(strings.TrimSpace(d.APNSEnv))
		switch d.APNSEnv {
		case APNSEnvSandbox, APNSEnvProd:
		case "":
			return Device{}, fmt.Errorf("%w：iOS 设备必须带 apnsEnv（sandbox/prod）",
				ErrInvalidDevice)
		default:
			return Device{}, fmt.Errorf("%w：apnsEnv 只能是 sandbox 或 prod，实际 %q",
				ErrInvalidDevice, d.APNSEnv)
		}
	} else {
		// Android 走 FCM，不需要 apnsEnv；传了就清掉，避免库里留无意义值。
		d.APNSEnv = ""
	}

	d.DeviceID = strings.TrimSpace(d.DeviceID)
	return d, nil
}

// Notification 是一条要推送的通知。
//
// 刻意只说「标题 + 正文 + 深链」，不暴露平台差异（APNs 的 alert、
// FCM 的 notification/message 结构由各自实现去拼）。
type Notification struct {
	Title string
	Body  string

	// Data 是随通知带过去的结构化数据，客户端点开时用于跳转。
	// 例：{"taskKey":"300529211:1","route":"tasks"}
	Data map[string]string

	// CollapseKey 让同一类通知在系统通知栏里合并，不刷屏。
	// 例：固定为 "task_board" 时，多次新任务提醒只占一条。
	CollapseKey string

	// Badge 是要显示的角标数（iOS 用；Android 多数启动器忽略）。
	Badge int
}

// PushResult 是一次发送的结果。
//
// Sent/Failed 分开计数而不是只回 error：多设备推送里「部分成功」是常态，
// 把部分失败当整体失败会让调用方误以为一条都没发出去。
type PushResult struct {
	Sent   int
	Failed int
	// Reasons 记每个失败设备的原因，便于排查（如 token 失效）。
	Reasons []string
}

// PushSender 是推送通道的抽象。
//
// 与 platform.HTTPDoer 同风格：接口定义在业务侧，实现在 infra 侧。
type PushSender interface {
	// Send 向单台设备发一条通知。
	Send(ctx context.Context, d Device, n Notification) error
}

// NoopSender 只记日志、不真发。
//
// P3 默认实现。它让「判新 → 决定该推 → 组装通知」这条链在没有任何
// 证书的情况下也能完整跑通并被测试覆盖。
type NoopSender struct {
	// Logf 可为 nil；给了就能在测试里断言「本来要推什么」。
	Logf func(format string, args ...any)
}

// Send 记录意图并返回成功。
func (s NoopSender) Send(_ context.Context, d Device, n Notification) error {
	if s.Logf != nil {
		s.Logf("push(noop): user=%d platform=%s title=%q body=%q data=%v",
			d.UserID, d.Platform, n.Title, n.Body, n.Data)
	}
	return nil
}

// ShouldPush 判断一条通知此刻该不该推。
//
// 这段判断是本功能最容易「打扰用户」的地方，规则集中在此处便于审阅：
//
//  1. 用户已忽略该任务 → 不推（他明确表示不想看）。
//  2. 深夜静默：22:00–08:00 不推，除非任务在 24 小时内截止
//     （临期必须提醒，否则用户睡醒就过期了）。
//  3. 同一类通知 5 分钟内已推过 → 不推（节流）。
//
// now 与 lastPushAt 由调用方传入，便于测试注入固定时刻。
func ShouldPush(it Item, now time.Time, lastPushAt *time.Time, loc *time.Location) bool {
	if it.DismissedAt != nil {
		return false
	}
	if loc == nil {
		loc = time.Local
	}

	// 深夜静默
	local := now.In(loc)
	hour := local.Hour()
	isNight := hour >= 22 || hour < 8
	if isNight {
		// 只有临期才破例：24 小时内截止。
		if it.Deadline == nil || it.Deadline.Sub(now) > 24*time.Hour || it.Deadline.Before(now) {
			return false
		}
	}

	// 节流：5 分钟内不重复推同类
	if lastPushAt != nil && now.Sub(*lastPushAt) < 5*time.Minute {
		return false
	}
	return true
}

// BuildNewTaskNotification 为「有 N 个新任务」组装一条汇总通知。
//
// 为什么是汇总一条而不是每个任务一条：
// 一门课可能有五六个新作业，逐条推会在通知栏刷屏，用户会直接关掉通知权限。
func BuildNewTaskNotification(items []Item) Notification {
	n := len(items)
	if n == 0 {
		return Notification{}
	}

	// 标题
	title := fmt.Sprintf("有 %d 个新任务待完成", n)

	// 正文取最近截止的一条做示例，让用户一眼知道是什么
	first := items[0]
	for _, it := range items {
		if it.Deadline == nil {
			continue
		}
		if first.Deadline == nil || it.Deadline.Before(*first.Deadline) {
			first = it
		}
	}

	body := first.CourseName + "・" + first.TaskName
	if first.Deadline != nil {
		body += "（" + first.Deadline.Format("01-02 15:04") + " 截止）"
	}

	data := map[string]string{
		"route": "tasks",
	}
	// 单条时带 taskKey，多条时让客户端自己拉列表（避免超长 payload）。
	if n == 1 {
		data["taskKey"] = first.TaskKey
	}

	return Notification{
		Title:       title,
		Body:        body,
		Data:        data,
		CollapseKey: "task_board",
		Badge:       n,
	}
}
