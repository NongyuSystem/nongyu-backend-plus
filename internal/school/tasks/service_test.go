package tasks

import (
	"context"
	"strings"
	"testing"
	"time"
)

// fixedClock 返回一个固定时刻，避免测试依赖真实时间导致不稳定。
func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func newTestService(t *testing.T) (*Service, *MemoryStore, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	svc := New(store).WithClock(fixedClock(now))
	return svc, store, now
}

// 一条最小可用的回传数据。
func sampleCourses() []SyncCourse {
	return []SyncCourse{
		{
			ClassID:    "300529211",
			CourseName: "人工智能导论",
			Tasks: []SyncTask{
				{
					TaskID:    "1",
					TaskName:  "实验报告汇总",
					TaskType:  "上传文件",
					Deadline:  "2026-12-31T23:59:00+08:00",
					Status:    StatusUnsubmitted,
					CanSubmit: true,
				},
			},
		},
	}
}

// TestTaskKeyIsComposite 锁住最核心的一条：taskid 在每门课内部独立编号。
//
// 实测：ClassTasks?classid=300529211 与 ?classid=300539222 都有 taskid=1。
// 若主键只用 taskid，两条不同的作业会互相覆盖成一个。
func TestTaskKeyIsComposite(t *testing.T) {
	a := TaskKey("300529211", "1")
	b := TaskKey("300539222", "1")
	if a == b {
		t.Fatalf("不同课程的相同 taskid 必须得到不同 taskKey，实际都是 %q", a)
	}
	if a != "300529211:1" {
		t.Fatalf("taskKey 形态应为 classid:taskid，实际 %q", a)
	}
}

// TestTaskKeyTrimsSpaces 防止客户端回传带空白的 id 造成重复条目。
func TestTaskKeyTrimsSpaces(t *testing.T) {
	if got := TaskKey(" 300529211 ", "\t1\n"); got != "300529211:1" {
		t.Fatalf("应去掉首尾空白，实际 %q", got)
	}
}

// TestSyncCreatesNewTask 验证首次回传被识别为新任务。
func TestSyncCreatesNewTask(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	res, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()})
	if err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if res.Added != 1 || res.Unchanged != 0 || res.Updated != 0 {
		t.Fatalf("应 added=1，实际 added=%d updated=%d unchanged=%d",
			res.Added, res.Updated, res.Unchanged)
	}
	if len(res.NewTaskKeys) != 1 || res.NewTaskKeys[0] != "300529211:1" {
		t.Fatalf("newTaskKeys 应为 [300529211:1]，实际 %v", res.NewTaskKeys)
	}
	if !res.ShouldNotify {
		t.Fatal("有新任务时 shouldNotify 应为 true")
	}
}

// TestSyncIsIdempotent 是幂等的核心保证：同一份数据重复回传必须全 unchanged。
//
// 这条如果破了，客户端每次轮询都会「发现新任务」并疯狂弹通知。
func TestSyncIsIdempotent(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	in := SyncInput{UserID: 202502204, Courses: sampleCourses()}

	if _, err := svc.Sync(ctx, in); err != nil {
		t.Fatalf("首次 Sync 失败：%v", err)
	}
	res, err := svc.Sync(ctx, in)
	if err != nil {
		t.Fatalf("二次 Sync 失败：%v", err)
	}
	if res.Added != 0 || res.Updated != 0 || res.Unchanged != 1 {
		t.Fatalf("重复回传应全 unchanged，实际 added=%d updated=%d unchanged=%d",
			res.Added, res.Updated, res.Unchanged)
	}
	if len(res.NewTaskKeys) != 0 {
		t.Fatalf("重复回传不该产生 newTaskKeys，实际 %v", res.NewTaskKeys)
	}
	if res.ShouldNotify {
		t.Fatal("无新任务时 shouldNotify 应为 false")
	}
}

// TestSyncDetectsDeadlineChange 验证「老师改截止时间」被识别为变更。
//
// 这是不用「taskKey 出现过就算旧」的原因：taskKey 没变，
// 但截止时间提前了，用户必须被提醒。
func TestSyncDetectsDeadlineChange(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("首次 Sync 失败：%v", err)
	}

	changed := sampleCourses()
	changed[0].Tasks[0].Deadline = "2026-12-20T23:59:00+08:00" // 提前了
	res, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: changed})
	if err != nil {
		t.Fatalf("二次 Sync 失败：%v", err)
	}
	if res.Updated != 1 {
		t.Fatalf("截止时间变化应计 updated=1，实际 updated=%d added=%d",
			res.Updated, res.Added)
	}
	if res.Added != 0 {
		t.Fatal("不是新任务，不该计入 added")
	}
}

// TestSyncDetectsStatusChange 验证提交状态变化也算变更。
func TestSyncDetectsStatusChange(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("首次 Sync 失败：%v", err)
	}

	submitted := sampleCourses()
	submitted[0].Tasks[0].Status = StatusSubmitted
	res, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: submitted})
	if err != nil {
		t.Fatalf("二次 Sync 失败：%v", err)
	}
	if res.Updated != 1 {
		t.Fatalf("状态变化应计 updated=1，实际 %d", res.Updated)
	}
}

// TestSyncPreservesUserState 是「sync 不覆盖用户态」的红线测试。
//
// 先标记已读，再回传同样数据；已读状态必须还在。
// 否则用户读完立刻又被刷回未读，角标永远清不掉。
func TestSyncPreservesUserState(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if _, err := svc.Ack(ctx, AckInput{
		UserID: 202502204, Action: ActionRead, TaskKeys: []string{"300529211:1"},
	}); err != nil {
		t.Fatalf("Ack read 失败：%v", err)
	}

	// 再回传同样的数据
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("二次 Sync 失败：%v", err)
	}

	it, err := svc.store.Get(ctx, 202502204, "300529211:1")
	if err != nil {
		t.Fatalf("Get 失败：%v", err)
	}
	if it.ReadAt == nil {
		t.Fatal("sync 覆盖了用户态：已读标记丢失")
	}
}

// TestAckDoesNotTouchEOLFields 是另一条红线：ack 不许改 EOL 侧字段。
func TestAckDoesNotTouchEOLFields(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	before, err := svc.store.Get(ctx, 202502204, "300529211:1")
	if err != nil {
		t.Fatalf("Get 失败：%v", err)
	}

	if _, err := svc.Ack(ctx, AckInput{
		UserID: 202502204, Action: ActionRead, TaskKeys: []string{"300529211:1"},
	}); err != nil {
		t.Fatalf("Ack 失败：%v", err)
	}

	after, err := svc.store.Get(ctx, 202502204, "300529211:1")
	if err != nil {
		t.Fatalf("Get 失败：%v", err)
	}
	if after.Fingerprint != before.Fingerprint {
		t.Fatal("ack 改动了 fingerprint —— 两条写路径字段集必须不相交")
	}
	if after.Status != before.Status || after.TaskName != before.TaskName {
		t.Fatal("ack 改动了 EOL 侧字段")
	}
}

// TestSyncDoesNotDeleteOnEmpty 验证「空回传不清空任务板」。
//
// 一次解析失败或某学期确实没课，不该让用户的任务板清空。
func TestSyncDoesNotDeleteOnEmpty(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	// 空回传
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: nil}); err != nil {
		t.Fatalf("空回传失败：%v", err)
	}

	items, err := svc.store.List(ctx, 202502204, true)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(items) != 1 {
		t.Fatalf("空回传不该删除数据，实际剩 %d 条", len(items))
	}
}

// TestSyncRejectsInvalidStatus 验证未知状态被拒，而不是静默归为未提交。
//
// 静默归类会把「解析器出错」变成「看起来正常但其实错了的数据」。
func TestSyncRejectsInvalidStatus(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	bad := sampleCourses()
	bad[0].Tasks[0].Status = "weird"
	_, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: bad})
	if err == nil {
		t.Fatal("未知 status 必须报错")
	}
	if !strings.Contains(err.Error(), "未知 status") {
		t.Fatalf("错误信息应指明 status 问题，实际：%v", err)
	}
}

// TestSyncRejectsBadDeadline 验证 deadline 必须是 RFC3339。
//
// 宽松解析会让「客户端时区搞错」静默通过，随后按错误时间提醒用户。
func TestSyncRejectsBadDeadline(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	bad := sampleCourses()
	bad[0].Tasks[0].Deadline = "2026-12-31 23:59" // 缺时区
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: bad}); err == nil {
		t.Fatal("非 RFC3339 的 deadline 必须报错")
	}
}

// TestSyncRejectsMissingTaskID 验证缺 taskId 被拒。
func TestSyncRejectsMissingTaskID(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	bad := sampleCourses()
	bad[0].Tasks[0].TaskID = "  "
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: bad}); err == nil {
		t.Fatal("缺 taskId 必须报错")
	}
}

// TestSyncRejectsMissingCourseID 验证缺 classId 被拒。
func TestSyncRejectsMissingCourseID(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	bad := sampleCourses()
	bad[0].ClassID = ""
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: bad}); err == nil {
		t.Fatal("缺 classId 必须报错")
	}
}

// TestSyncRejectsTooManyCourses 验证上限生效。
func TestSyncRejectsTooManyCourses(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	many := make([]SyncCourse, maxCoursesPerSync+1)
	for i := range many {
		many[i] = SyncCourse{ClassID: "c" + string(rune('a'+i%26))}
	}
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: many}); err == nil {
		t.Fatal("超上限必须报错")
	}
}

// TestBoardSummary 验证汇总数字。
func TestBoardSummary(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	courses := sampleCourses()
	courses[0].Tasks = append(courses[0].Tasks, SyncTask{
		TaskID: "2", TaskName: "习题1", Status: StatusSubmitted, CanSubmit: false,
	})
	if _, err := svc.Sync(ctx, SyncInput{UserID: 202502204, Courses: courses}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}

	b, err := svc.Board(ctx, 202502204, false)
	if err != nil {
		t.Fatalf("Board 失败：%v", err)
	}
	if b.Summary.Total != 2 {
		t.Fatalf("total 应为 2，实际 %d", b.Summary.Total)
	}
	if b.Summary.Unsubmitted != 1 {
		t.Fatalf("unsubmitted 应为 1，实际 %d", b.Summary.Unsubmitted)
	}
	if b.Summary.Unread != 2 {
		t.Fatalf("unread 应为 2（都没读过），实际 %d", b.Summary.Unread)
	}
}

// TestBoardSortsByDeadline 验证按截止时间升序，无截止排最后。
func TestBoardSortsByDeadline(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	courses := []SyncCourse{{
		ClassID: "c1", CourseName: "课",
		Tasks: []SyncTask{
			{TaskID: "1", TaskName: "无截止", Status: StatusUnsubmitted},
			{TaskID: "2", TaskName: "晚", Deadline: "2026-12-31T23:59:00+08:00", Status: StatusUnsubmitted},
			{TaskID: "3", TaskName: "早", Deadline: "2026-12-10T23:59:00+08:00", Status: StatusUnsubmitted},
		},
	}}
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: courses}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}

	b, err := svc.Board(ctx, 1, false)
	if err != nil {
		t.Fatalf("Board 失败：%v", err)
	}
	if len(b.Items) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(b.Items))
	}
	if b.Items[0].TaskName != "早" {
		t.Fatalf("最早截止应排第一，实际 %q", b.Items[0].TaskName)
	}
	if b.Items[2].TaskName != "无截止" {
		t.Fatalf("无截止应排最后，实际 %q", b.Items[2].TaskName)
	}
}

// TestAckDismissHidesFromDefaultList 验证忽略后默认列表看不到。
func TestAckDismissHidesFromDefaultList(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if _, err := svc.Ack(ctx, AckInput{
		UserID: 1, Action: ActionDismiss, TaskKeys: []string{"300529211:1"},
	}); err != nil {
		t.Fatalf("Ack dismiss 失败：%v", err)
	}

	b, err := svc.Board(ctx, 1, false)
	if err != nil {
		t.Fatalf("Board 失败：%v", err)
	}
	if len(b.Items) != 0 {
		t.Fatalf("忽略后默认列表应为空，实际 %d 条", len(b.Items))
	}

	// includeDismissed=true 时应能看到
	b2, err := svc.Board(ctx, 1, true)
	if err != nil {
		t.Fatalf("Board 失败：%v", err)
	}
	if len(b2.Items) != 1 {
		t.Fatalf("includeDismissed=true 应看到 1 条，实际 %d", len(b2.Items))
	}
}

// TestAckRestore 验证恢复后重新算新任务。
func TestAckRestore(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	if _, err := svc.Ack(ctx, AckInput{
		UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"},
	}); err != nil {
		t.Fatalf("Ack read 失败：%v", err)
	}
	res, err := svc.Ack(ctx, AckInput{
		UserID: 1, Action: ActionRestore, TaskKeys: []string{"300529211:1"},
	})
	if err != nil {
		t.Fatalf("Ack restore 失败：%v", err)
	}
	if res.Affected != 1 {
		t.Fatalf("restore 应影响 1 条，实际 %d", res.Affected)
	}
	if res.UnreadLeft != 1 {
		t.Fatalf("恢复后未读数应为 1，实际 %d", res.UnreadLeft)
	}
}

// TestAckIsIdempotent 验证重复标记已读只计一次。
func TestAckIsIdempotent(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	first, err := svc.Ack(ctx, AckInput{UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"}})
	if err != nil {
		t.Fatalf("首次 Ack 失败：%v", err)
	}
	second, err := svc.Ack(ctx, AckInput{UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"}})
	if err != nil {
		t.Fatalf("二次 Ack 失败：%v", err)
	}
	if first.Affected != 1 || second.Affected != 0 {
		t.Fatalf("第二次应 affected=0，实际 first=%d second=%d", first.Affected, second.Affected)
	}
}

// TestAckUnknownKeyIsSilent 验证对不存在的 key 静默跳过（客户端可能基于旧列表发请求）。
func TestAckUnknownKeyIsSilent(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	res, err := svc.Ack(ctx, AckInput{
		UserID: 1, Action: ActionRead, TaskKeys: []string{"nope:1"},
	})
	if err != nil {
		t.Fatalf("未知 key 不该报错，实际 %v", err)
	}
	if res.Affected != 0 {
		t.Fatalf("未知 key 应 affected=0，实际 %d", res.Affected)
	}
}

// TestAckRejectsUnknownAction 验证未知 action 被拒。
func TestAckRejectsUnknownAction(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Ack(ctx, AckInput{
		UserID: 1, Action: "delete", TaskKeys: []string{"a:1"},
	}); err == nil {
		t.Fatal("未知 action 必须报错")
	}
}

// TestUsersAreIsolated 验证任务板按用户隔离。
//
// 同一台设备换账号后，绝不能看到上一个人的作业。
func TestUsersAreIsolated(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 111, Courses: sampleCourses()}); err != nil {
		t.Fatalf("用户111 Sync 失败：%v", err)
	}

	b, err := svc.Board(ctx, 222, false)
	if err != nil {
		t.Fatalf("用户222 Board 失败：%v", err)
	}
	if len(b.Items) != 0 {
		t.Fatalf("用户222 不该看到用户111 的数据，实际 %d 条", len(b.Items))
	}
}

// TestSyncStateTracksLastSync 验证同步水位被记录。
func TestSyncStateTracksLastSync(t *testing.T) {
	svc, _, now := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}
	st, err := svc.store.SyncState(ctx, 1)
	if err != nil {
		t.Fatalf("SyncState 失败：%v", err)
	}
	if st.LastSyncAt == nil {
		t.Fatal("LastSyncAt 应被记录")
	}
	if !st.LastSyncAt.Equal(now) {
		t.Fatalf("LastSyncAt 应为注入的时钟时刻，实际 %v", st.LastSyncAt)
	}
}

// TestSyncEmptyCourseListDoesNotPanic 验证空课程列表被容忍。
func TestSyncEmptyCourseListDoesNotPanic(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()

	res, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: []SyncCourse{}})
	if err != nil {
		t.Fatalf("空列表不该报错，实际 %v", err)
	}
	if res.Added != 0 || res.Updated != 0 {
		t.Fatalf("空列表应全 0，实际 %+v", res)
	}
}

// TestFingerprintStableAcrossCalls 验证指纹对同一内容稳定。
//
// 若不稳定，每次同步都会判成 changed，updated 永远非 0。
func TestFingerprintStableAcrossCalls(t *testing.T) {
	d := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	it := Item{TaskKey: "c:1", TaskName: "n", Deadline: &d, Status: StatusUnsubmitted}

	fp1 := it.ComputeFingerprint()
	fp2 := it.ComputeFingerprint()
	if fp1 != fp2 {
		t.Fatalf("同一内容的指纹必须稳定：%q vs %q", fp1, fp2)
	}
	// 再构造一个「等价但不同对象」的，也要一致
	it2 := Item{TaskKey: "c:1", TaskName: "n", Deadline: &d, Status: StatusUnsubmitted}
	if it2.ComputeFingerprint() != fp1 {
		t.Fatal("等价内容的指纹必须一致")
	}
}

// TestFingerprintIgnoresCourseName 验证课程改名不触发「有新任务」。
//
// 课程名不进指纹：老师改课程显示名不该让全班收到「新作业」通知。
func TestFingerprintIgnoresCourseName(t *testing.T) {
	d := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	a := Item{TaskKey: "c:1", TaskName: "n", Deadline: &d, Status: StatusUnsubmitted, CourseName: "旧名"}
	b := Item{TaskKey: "c:1", TaskName: "n", Deadline: &d, Status: StatusUnsubmitted, CourseName: "新名"}
	if a.ComputeFingerprint() != b.ComputeFingerprint() {
		t.Fatal("课程改名不该改变指纹")
	}
}
