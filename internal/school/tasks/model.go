// Package tasks 是「用户任务板」子域：把 EOL 课程学习平台的作业数据
// 汇总成一个用户可见、可标记已读的任务列表。
//
// 设计要点（详见 docs/tech/方案-用户任务板.md）：
//
//   - 后端**不主动爬**。客户端按 GET /school/tasks/recipes 下发的配方直连 EOL，
//     解析 HTML 后 POST /school/tasks/sync 回传。这与 school/jiaowu 的 cache_miss
//     是同一套「客户端纯执行器」哲学。
//
//   - 唯一标识是 classid:taskid 复合键。EOL 的 taskid 在**每个课程内部独立编号**，
//     不同课程会出现相同 taskid（实测 300529211:1 与 300539222:1 同时存在），
//     单用 taskid 会把不同课程的作业合并成一条。
//
//   - 「新任务」用内容指纹判定，而不是「taskKey 是否出现过」：
//     老师改了截止时间时 taskKey 不变但 fingerprint 变，用「出现过就不算新」
//     会漏报这类变更。
package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// 任务状态。EOL 没有独立的状态接口，靠表格形态判定（已实测）：
//   - #mytable1（8 列）  = 未提交
//   - #mytable2（11 列） = 已提交，操作列可能为「已锁定」
const (
	StatusUnsubmitted = "unsubmitted"
	StatusSubmitted   = "submitted"
	StatusLocked      = "locked"
)

// TaskKeySeparator 是 classid 与 taskid 之间的分隔符。
//
// 用冒号是因为 EOL 的 id 都是纯数字，冒号不会出现在任一段里，
// 拼接结果无歧义（不像用下划线，将来若出现带下划线的 id 会混淆）。
const TaskKeySeparator = ":"

// TaskKey 由 classid 与 taskid 组成稳定主键。
//
// 务必用本函数而不是手工拼串：判重、去重、前端回传的 ack 都依赖同一分段规则。
func TaskKey(classID, taskID string) string {
	return strings.TrimSpace(classID) + TaskKeySeparator + strings.TrimSpace(taskID)
}

// Item 是任务板的一条记录。
//
// 字段分两组，**修改时必须分清**：
//   - EOL 侧（由 sync 写）：ClassID/TaskID/CourseName/TaskName/TaskType/Deadline/
//     Status/CanSubmit/CanResubmit/LastSyncedAt
//   - 用户侧（只由 ack 写）：ReadAt/DismissedAt
//
// 两条写路径的字段集必须不相交：sync 不许碰 ReadAt，ack 不许碰 Fingerprint。
// 混了就会出现「标记已读后又被同步刷回未读」。
type Item struct {
	UserID int64

	// TaskKey 是 classid:taskid，主键的一部分。
	TaskKey string
	// ClassID 与 TaskID 分开存：前端下钻要用 classid 拼 URL，用 taskid 定位行。
	ClassID string
	TaskID  string

	CourseName string
	TaskName   string
	TaskType   string

	// Deadline 可能为空（EOL 有些任务没有截止时间）。
	Deadline *time.Time

	Status      string
	CanSubmit   bool
	CanResubmit bool

	// Fingerprint 是内容指纹，用于判「这个 taskKey 有没有实质变化」。
	Fingerprint string

	// FirstSeenAt 记录首次出现时刻，用于「新任务」排序。
	FirstSeenAt time.Time
	LastSyncedAt time.Time

	// 用户态：只由 ack 写，sync 永不覆盖。
	ReadAt      *time.Time
	DismissedAt *time.Time
}

// IsNew 判断该条目对用户是否算「未读的新任务」。
//
// 规则：没读过、且没被手动忽略。注意**不**看 FirstSeenAt 距现在多久——
// 用户三天没打开 App，三天前的任务对他仍然是新的。
func (it Item) IsNew() bool {
	return it.ReadAt == nil && it.DismissedAt == nil
}

// ComputeFingerprint 计算内容指纹。
//
// 为什么不叫 Fingerprint：与字段 Fingerprint 重名会编译失败
// （Go 不允许同名字段与方法），字段存的是算好的值，方法负责算。
//
// 为什么不用「taskKey 是否出现过」判新：
// 老师把截止时间从 12-31 改到 12-20，taskKey 完全没变，
// 若按「出现过就不算新」就永远不会提醒用户——而这恰恰是最该提醒的情况。
//
// 参与指纹的字段：taskKey、任务名、截止时间、状态。
// 不含 CourseName/TaskType：课程改名或类型文案微调不该触发「有新任务」。
func (it Item) ComputeFingerprint() string {
	deadline := ""
	if it.Deadline != nil {
		// 用 RFC3339 而非默认 String()：后者带单调时钟后缀，同一时刻两次调用结果不同。
		deadline = it.Deadline.UTC().Format(time.RFC3339)
	}
	h := sha256.New()
	// 用 \x00 分隔，避免字段内容里出现分隔符导致不同组合撞同一串。
	parts := []string{it.TaskKey, it.TaskName, deadline, it.Status}
	for _, p := range parts {
		h.Write([]byte(strings.TrimSpace(p)))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SyncCourse 是客户端回传的一门课的解析结果。
type SyncCourse struct {
	ClassID    string       `json:"classId"`
	CourseName string       `json:"courseName"`
	Tasks      []SyncTask   `json:"tasks"`
}

// SyncTask 是客户端回传的单条任务。
//
// 这些字段都由客户端从 EOL 的 HTML 里解析出来。后端**不做二次抓取**
// （决策②：纯客户端轮询，后端零出站），因此这里的值如实入库即可，
// 但要做基本校验（见 validate.go）挡住明显非法/自相矛盾的数据。
type SyncTask struct {
	TaskID      string `json:"taskId"`
	TaskName    string `json:"taskName"`
	TaskType    string `json:"taskType"`
	Deadline    string `json:"deadline"` // RFC3339 或空
	Status      string `json:"status"`
	CanSubmit   bool   `json:"canSubmit"`
	CanResubmit bool   `json:"canResubmit"`
}

// SyncResult 是一次同步的效果回执。
type SyncResult struct {
	Added     int      `json:"added"`
	Updated   int      `json:"updated"`
	Unchanged int      `json:"unchanged"`
	NewTaskKeys []string `json:"newTaskKeys"`
	// ShouldNotify 告诉客户端「要不要弹本地通知」。
	// 后端不直接推，避免同一件事既弹本地通知又发系统推送。
	ShouldNotify bool `json:"shouldNotify"`
	// Push 是本轮系统推送的结果（P3）。
	// 没配推送通道或没有新任务时为零值（sent=0）。
	// 推送失败**不影响** sync 的成功语义——它是旁路。
	Push PushResult `json:"push"`
}

// SyncState 是同步水位，用于决定 needSync。
type SyncState struct {
	UserID        int64
	LastSyncAt    *time.Time
	LastRecipeAt  *time.Time
	// ConsecutiveMiss 是连续「无新任务」的次数，用于逐步降低推送频率。
	ConsecutiveMiss int
}
