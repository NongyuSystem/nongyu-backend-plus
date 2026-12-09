package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 校验相关错误。handler 据此回 400（客户端数据非法）而不是 500（服务端故障）。
var (
	ErrInvalidCourse  = errors.New("tasks: 课程数据非法")
	ErrInvalidTask    = errors.New("tasks: 任务数据非法")
	ErrTooManyCourses = errors.New("tasks: 单次回传课程过多")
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
type Service struct {
	store Store
	now   nowFunc
}

// New 构造 Service。store 必须非 nil。
func New(store Store) *Service {
	if store == nil {
		panic("tasks: New 需要非 nil 的 Store")
	}
	return &Service{store: store, now: time.Now}
}

// WithClock 注入时钟（测试用）。
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// SyncInput 是一次同步的入参。
type SyncInput struct {
	UserID   int64
	Semester string
	FetchedAt time.Time
	Courses  []SyncCourse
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
	var res SyncResult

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
	return res, nil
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
		UserID:      userID,
		TaskKey:     TaskKey(classID, taskID),
		ClassID:     classID,
		TaskID:      taskID,
		CourseName:  strings.TrimSpace(courseName),
		TaskName:    name,
		TaskType:    strings.TrimSpace(t.TaskType),
		Deadline:    deadline,
		Status:      status,
		CanSubmit:   t.CanSubmit,
		CanResubmit: t.CanResubmit,
		FirstSeenAt: now,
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
	Items    []Item
	Summary  Summary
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
