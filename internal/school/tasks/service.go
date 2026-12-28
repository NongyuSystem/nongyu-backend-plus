package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 校验相关错误。handler 据此回 400（客户端数据非法）而不是 500（服务端故障）。
//
// 文案**不带包名前缀**：这些错误会被 handler 直接 err.Error() 回给客户端
// （见 handler.go 的 writeSyncError），写成「tasks: 课程数据非法」会把内部
// 包名露给用户。
var (
	ErrInvalidCourse  = errors.New("课程数据非法")
	ErrInvalidTask    = errors.New("任务数据非法")
	ErrTooManyCourses = errors.New("单次回传课程过多")
)

// 单次回传的上限。EOL 实测一学期 4~10 门课、每门 1~30 个任务，
// 这里留足余量同时挡住「一次塞十万条」的滥用。
const (
	maxCoursesPerSync = 50
	maxTasksPerCourse = 500
)

// nowFunc 让服务拿到可注入的时钟。
type nowFunc func() time.Time

// Service 是任务板的业务门面。
//
// 依赖只有一个 Store：P0 阶段不需要 webvpn 票库、不需要推送发送器，
// 因此可以裸跑测试（这正是先做 P0 的原因）。
//
// P3 追加两个**可选**依赖：PushSender 与推送用的时区。
// 两者都可为 nil——未配证书时退化为 NoopSender，业务判断不受影响。
type Service struct {
	store Store
	now   nowFunc

	// push 为 nil 表示推送未启用（sync 仍照常工作，只是不推）。
	push PushSender
	// pushLoc 是「深夜静默」判断用的时区，nil 时用 time.Local。
	pushLoc *time.Location
	// lastPushAt 记录每个用户上次推送时刻，用于 5 分钟节流。
	// 放内存而不是库：节流是尽力而为的优化，重启后清空无副作用。
	//
	// **必须加锁**：这是进程级单例上的共享可变 map，而 PushNewTasks 在
	// HTTP 请求路径上被并发调用（同一用户多设备、或多端同时 sync）。
	// Go 的 map 并发读写在 runtime 层直接 throw（不是 panic），
	// gin.Recovery() 拦不住，整个进程会立刻退出。
	// 而且读写之间隔着 ListDevices + FCM 网络 I/O，竞态窗口被拉得很宽。
	pushMu     sync.Mutex
	lastPushAt map[int64]time.Time

	// tickets 是取网关票的能力（P2）。为 nil 表示未接票库，
	// 此时 recipes 会如实返回 session=unavailable，而不是下发打不开的地址。
	tickets TicketProvider

	// eolWarmer 用网关票预热 EOL 的 CAS 会话（可选）。
	//
	// EOL 与统一认证是两套会话：只带网关票去请求编码后的 EOL 地址会 302 到
	// EOL /LoginCAS。接入它之后，recipes 会在服务端把 EOL 会话换出来，
	// 下发「直连 EOL 地址 + EOL 会话 Cookie」；为 nil 时退回旧的「编码地址 + 网关票」。
	eolWarmer EOLSessionWarmer
}

// New 构造 Service。store 必须非 nil。
func New(store Store) *Service {
	if store == nil {
		panic("tasks: New 需要非 nil 的 Store")
	}
	return &Service{
		store:      store,
		now:        time.Now,
		lastPushAt: make(map[int64]time.Time),
	}
}

// WithClock 注入时钟（测试用）。
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// WithPush 注入推送通道。
//
// push 为 nil 时等同于禁用推送；装配层在未配证书时传 nil 或 NoopSender 都行，
// 区别只是 Noop 会留一条日志便于确认「本来要推什么」。
func (s *Service) WithPush(push PushSender, loc *time.Location) *Service {
	s.push = push
	if loc != nil {
		s.pushLoc = loc
	}
	return s
}

// WithTicketProvider 注入网关票取用能力（P2）。
//
// 为 nil 时 recipes 会返回 session=unavailable——这是如实汇报，
// 比下发一个打不开的地址更有用（客户端可据此引导用户重新登录）。
func (s *Service) WithTicketProvider(p TicketProvider) *Service {
	s.tickets = p
	return s
}

// WithEOLSessionWarmer 注入 EOL 会话预热能力（需要网关票）。
func (s *Service) WithEOLSessionWarmer(w EOLSessionWarmer) *Service {
	s.eolWarmer = w
	return s
}

// SyncInput 是一次同步的入参。
type SyncInput struct {
	UserID    int64
	Semester  string
	FetchedAt time.Time
	Courses   []SyncCourse
}

// Sync 处理客户端回传的解析结果。
//
// 语义（与方案 §4.2 一致）：
//   - 逐门课、逐任务 Upsert，按 (userID, taskKey) 幂等；
//   - 新出现的 taskKey 计入 added 并进 newTaskKeys；
//   - 指纹变化计入 updated；
//   - 其余计入 unchanged；
//   - 只统计「本次真正产生变化」的，便于客户端决定要不要提示用户。
//
// 幂等性：同一份数据重复回传，第二次应全部 unchanged。
func (s *Service) Sync(ctx context.Context, in SyncInput) (SyncResult, error) {
	// NewTaskKeys 显式初始化为空切片：没有新任务时 JSON 也要是 []，不能是 null，
	// 否则客户端按非空数组解析会直接报错（实测第二次同步踩到）。
	res := SyncResult{NewTaskKeys: []string{}}

	if in.UserID == 0 {
		return res, errors.New("tasks: Sync 需要 userID")
	}
	if len(in.Courses) == 0 {
		// 空回传不算错（客户端可能某学期确实没课），但也不能当成「清空任务板」——
		// 绝不做任何删除，否则一次解析失败就会把用户的任务板清空。
		return res, s.touchSyncState(ctx, in.UserID)
	}
	if len(in.Courses) > maxCoursesPerSync {
		return res, fmt.Errorf("%w：%d > %d", ErrTooManyCourses, len(in.Courses), maxCoursesPerSync)
	}

	now := s.now()
	for _, c := range in.Courses {
		classID := strings.TrimSpace(c.ClassID)
		if classID == "" {
			return res, fmt.Errorf("%w：缺少 classId", ErrInvalidCourse)
		}
		if len(c.Tasks) > maxTasksPerCourse {
			return res, fmt.Errorf("%w：classId=%s 任务数 %d > %d",
				ErrInvalidCourse, classID, len(c.Tasks), maxTasksPerCourse)
		}

		for _, t := range c.Tasks {
			it, err := buildItem(in.UserID, classID, c.CourseName, t, now)
			if err != nil {
				return res, err
			}
			created, changed, err := s.store.Upsert(ctx, it)
			if err != nil {
				return res, err
			}
			switch {
			case created:
				res.Added++
				res.NewTaskKeys = append(res.NewTaskKeys, it.TaskKey)
			case changed:
				res.Updated++
			default:
				res.Unchanged++
			}
		}
	}

	res.ShouldNotify = len(res.NewTaskKeys) > 0

	if err := s.touchSyncState(ctx, in.UserID); err != nil {
		return res, err
	}
	// 连续无新任务时累加 miss，便于日后降频推送。
	st, _ := s.store.SyncState(ctx, in.UserID)
	if len(res.NewTaskKeys) > 0 {
		st.ConsecutiveMiss = 0
	} else {
		st.ConsecutiveMiss++
	}
	st.UserID = in.UserID
	if err := s.store.SaveSyncState(ctx, st); err != nil {
		return res, err
	}

	// 推送是旁路：失败只记在返回结构里，不影响 sync 的成功语义。
	if len(res.NewTaskKeys) > 0 {
		if newItems, err := s.collectNewItems(ctx, in.UserID, res.NewTaskKeys); err == nil {
			res.Push = s.PushNewTasks(ctx, in.UserID, newItems)
		}
	}
	return res, nil
}

// collectNewItems 按 taskKey 取出本次新增的条目，供推送使用。
//
// 单独查而不复用 Sync 过程中的对象：Upsert 返回后对象已被 store 层规范化
// （补 FirstSeenAt 等），再读一次能保证推的内容与板上看到的一致。
func (s *Service) collectNewItems(ctx context.Context, userID int64, keys []string) ([]Item, error) {
	out := make([]Item, 0, len(keys))
	for _, k := range keys {
		it, err := s.store.Get(ctx, userID, k)
		if err != nil {
			// 单条取不到不算失败：可能并发被忽略，跳过即可。
			continue
		}
		out = append(out, it)
	}
	return out, nil
}

// buildItem 把客户端回传的一条任务翻译成 Item，并做字段校验。
//
// 校验口径：**只挡明显非法/自相矛盾的数据**，不做「猜测性修正」。
// 例如 status=submitted 却又 canSubmit=false 是合法的（已锁定），
// 但 status 不在三个枚举值里就是客户端解析器出错，必须报错而不是静默归为未提交。
func buildItem(userID int64, classID, courseName string, t SyncTask, now time.Time) (Item, error) {
	taskID := strings.TrimSpace(t.TaskID)
	if taskID == "" {
		return Item{}, fmt.Errorf("%w：classId=%s 缺少 taskId", ErrInvalidTask, classID)
	}
	name := strings.TrimSpace(t.TaskName)
	if name == "" {
		return Item{}, fmt.Errorf("%w：classId=%s taskId=%s 缺少 taskName", ErrInvalidTask, classID, taskID)
	}

	status := strings.TrimSpace(t.Status)
	switch status {
	case StatusUnsubmitted, StatusSubmitted, StatusLocked:
		// ok
	case "":
		// 空状态按未提交处理：解析器可能没抓到操作列。
		// 这是「缺省值」而不是「猜错」——未提交是保守选择（宁可多提醒）。
		status = StatusUnsubmitted
	default:
		return Item{}, fmt.Errorf("%w：classId=%s taskId=%s 未知 status=%q",
			ErrInvalidTask, classID, taskID, status)
	}

	var deadline *time.Time
	if raw := strings.TrimSpace(t.Deadline); raw != "" {
		// EOL 页面里的时间无时区（形如 "2026-12-31 23:59"），
		// 客户端应已按 Asia/Shanghai 转成 RFC3339 再传。
		// 这里只接受 RFC3339：宽松解析会让「时区搞错」静默通过。
		d, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return Item{}, fmt.Errorf("%w：classId=%s taskId=%s deadline 需 RFC3339，实际 %q",
				ErrInvalidTask, classID, taskID, raw)
		}
		deadline = &d
	}

	it := Item{
		UserID:       userID,
		TaskKey:      TaskKey(classID, taskID),
		ClassID:      classID,
		TaskID:       taskID,
		CourseName:   strings.TrimSpace(courseName),
		TaskName:     name,
		TaskType:     strings.TrimSpace(t.TaskType),
		Deadline:     deadline,
		Status:       status,
		CanSubmit:    t.CanSubmit,
		CanResubmit:  t.CanResubmit,
		FirstSeenAt:  now,
		LastSyncedAt: now,
	}
	it.Fingerprint = it.ComputeFingerprint()
	return it, nil
}

// touchSyncState 记录「同步发生过」。
func (s *Service) touchSyncState(ctx context.Context, userID int64) error {
	st, err := s.store.SyncState(ctx, userID)
	if err != nil {
		return err
	}
	now := s.now()
	st.UserID = userID
	st.LastSyncAt = &now
	return s.store.SaveSyncState(ctx, st)
}

// AckInput 是用户态操作的入参。
type AckInput struct {
	UserID   int64
	Action   string
	TaskKeys []string
}

// AckAction 的合法取值。
const (
	ActionRead    = "read"
	ActionDismiss = "dismiss"
	ActionRestore = "restore"
)

// AckResult 是用户态操作的回执。
type AckResult struct {
	Affected int `json:"affected"`
	// UnreadLeft 让客户端能直接更新角标，不必再拉一次列表。
	UnreadLeft int `json:"unreadLeft"`
}

// Ack 处理已读/忽略/恢复。
//
// **只写用户态**，绝不触碰 EOL 侧字段（fingerprint/status/deadline）。
// 反之 Sync 也绝不覆盖 ReadAt/DismissedAt —— 两条路径字段集不相交。
func (s *Service) Ack(ctx context.Context, in AckInput) (AckResult, error) {
	var res AckResult
	if in.UserID == 0 {
		return res, errors.New("tasks: Ack 需要 userID")
	}
	if len(in.TaskKeys) == 0 {
		return res, errors.New("tasks: Ack 需要至少一个 taskKey")
	}

	now := s.now()
	var affected int
	var err error
	switch in.Action {
	case ActionRead:
		affected, err = s.store.MarkRead(ctx, in.UserID, in.TaskKeys, now)
	case ActionDismiss:
		affected, err = s.store.MarkDismissed(ctx, in.UserID, in.TaskKeys, now)
	case ActionRestore:
		affected, err = s.store.Restore(ctx, in.UserID, in.TaskKeys)
	default:
		return res, fmt.Errorf("tasks: 未知 action=%q（应为 read/dismiss/restore）", in.Action)
	}
	if err != nil {
		return res, err
	}
	res.Affected = affected

	// 顺带算未读数，省客户端一次往返。
	items, err := s.store.List(ctx, in.UserID, false)
	if err != nil {
		return res, err
	}
	for _, it := range items {
		if it.IsNew() {
			res.UnreadLeft++
		}
	}
	return res, nil
}

// Board 是任务板展示模型。
type Board struct {
	Items     []Item
	Summary   Summary
	SyncState SyncState
}

// Summary 是任务板汇总。
type Summary struct {
	Total           int
	Unsubmitted     int
	Unread          int
	NearestDeadline *time.Time
}

// Board 返回任务板与汇总。
func (s *Service) Board(ctx context.Context, userID int64, includeDismissed bool) (Board, error) {
	var b Board
	if userID == 0 {
		return b, errors.New("tasks: Board 需要 userID")
	}

	items, err := s.store.List(ctx, userID, includeDismissed)
	if err != nil {
		return b, err
	}
	b.Items = items
	b.Summary.Total = len(items)
	for _, it := range items {
		if it.Status == StatusUnsubmitted {
			b.Summary.Unsubmitted++
		}
		if it.IsNew() {
			b.Summary.Unread++
		}
		if it.Deadline != nil {
			if b.Summary.NearestDeadline == nil || it.Deadline.Before(*b.Summary.NearestDeadline) {
				d := *it.Deadline
				b.Summary.NearestDeadline = &d
			}
		}
	}

	st, err := s.store.SyncState(ctx, userID)
	if err != nil {
		return b, err
	}
	b.SyncState = st
	return b, nil
}

// ── 推送（P3）──────────────────────────────────────────────

// RegisterDevice 注册或改绑一台推送设备。
//
// 改绑语义：同一 token 换账号登录时必须落到新 userID 名下（store 层按 token 唯一，
// 用 upsert 覆盖 user_id）。否则旧账号登出后仍会收到新账号的推送。
func (s *Service) RegisterDevice(ctx context.Context, d Device) (Device, error) {
	if d.UserID == 0 {
		return Device{}, errors.New("tasks: RegisterDevice 需要 userID")
	}
	clean, err := ValidateDevice(d)
	if err != nil {
		return Device{}, err
	}
	if err := s.store.UpsertDevice(ctx, clean); err != nil {
		return Device{}, err
	}
	return clean, nil
}

// UnregisterDevice 在登出时禁用该设备的令牌。
//
// 不这么做的话，推送会成为「已登出用户仍被提醒」的信息泄漏渠道。
func (s *Service) UnregisterDevice(ctx context.Context, userID int64, deviceID string) (int, error) {
	if userID == 0 {
		return 0, errors.New("tasks: UnregisterDevice 需要 userID")
	}
	return s.store.DisableDevicesByDeviceID(ctx, userID, deviceID)
}

// PushNewTasks 把本次新出现的任务推给用户的所有设备。
//
// 设计取舍：
//   - **汇总成一条**通知，不是每条任务一个（否则通知栏刷屏，用户会直接关权限）；
//   - 推送是**旁路**：任何失败都只记在 PushResult 里，绝不向上返回错误——
//     推送发不出去不该让一次成功的同步变成失败响应；
//   - 无设备/被节流/深夜静默时安静返回，不算错误。
//
// items 应只包含本次新增且未被用户忽略的条目。
func (s *Service) PushNewTasks(ctx context.Context, userID int64, items []Item) PushResult {
	var res PushResult

	// 没有推送通道、没有新任务：直接返回（不记为失败）
	if s.push == nil || len(items) == 0 {
		return res
	}

	now := s.now()

	// 节流判定用第一条（同一批通知视为同类）。
	//
	// 读 lastPushAt 必须在锁内：与下面写它的是同一个 map，
	// 而本函数在 HTTP 请求路径上被并发调用。
	last, had := s.lastPushAtLocked(userID)
	var lastPtr *time.Time
	if had {
		v := last
		lastPtr = &v
	}
	// 只拿第一条做时间窗判断：同一批的发送时刻相同。
	if !ShouldPush(items[0], now, lastPtr, s.pushLoc) {
		return res
	}

	devices, err := s.store.ListDevices(ctx, userID)
	if err != nil || len(devices) == 0 {
		return res
	}

	n := BuildNewTaskNotification(items)
	for _, d := range devices {
		if err := s.push.Send(ctx, d, n); err != nil {
			res.Failed++
			res.Reasons = append(res.Reasons, err.Error())
			continue
		}
		res.Sent++
	}

	// 只有真的发出去了才更新时间戳，否则一次全失败会让后续 5 分钟都被节流。
	if res.Sent > 0 {
		s.setLastPushAt(userID, now)
	}
	return res
}

// lastPushAtLocked 读某用户上次推送时刻。
//
// 名字里的 Locked 是提示：本方法内部自己加锁，调用方不要在外面持锁，
// 否则容易和 setLastPushAt 形成「双重加锁顺序不一致」的死锁。
func (s *Service) lastPushAtLocked(userID int64) (time.Time, bool) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	t, ok := s.lastPushAt[userID]
	return t, ok
}

// setLastPushAt 记录某用户本次推送时刻。
func (s *Service) setLastPushAt(userID int64, at time.Time) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	// map 可能尚未初始化（WithPush 未调用过），这里惰性建。
	if s.lastPushAt == nil {
		s.lastPushAt = make(map[int64]time.Time)
	}
	s.lastPushAt[userID] = at
}
