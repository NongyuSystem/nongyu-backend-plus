package jiaowu

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/biztime"
	"nongyu-backend-plus/internal/school"
)

// mapOutboundError 把 platform 实现层产出的哨兵错误翻译成 school 统一错误码。
// 非哨兵错误原样返回（交由上层按内部错误处理）。
func mapOutboundError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, platform.ErrTargetDenied):
		return &school.Error{Code: school.CodeTargetDenied}
	case errors.Is(err, platform.ErrBlockedRedirect):
		return &school.Error{Code: school.CodeBlockedRedirect}
	case errors.Is(err, platform.ErrSessionExpired):
		return &school.Error{Code: school.CodeSessionExpired}
	default:
		return err
	}
}

const (
	maxLoginCodeLen = 32
	maxLoginUUIDLen = 128
)

// ErrCredentialRejected 表示学校统一身份认证侧明确拒绝了服务端保管的凭据
// （go-admin-tgt 已失效）：用户必须重新完成学校认证登录，重试无用。
//
// 由装配层的桥从 schoolauth.ErrCredentialRejected 翻译过来——jiaowu 子域
// 不 import schoolauth（架构边界）。与 ErrWebVPNTicketExpired 的区别：
// 后者是**网关票**失效（要重新登录 WebVPN），这个是**学校认证凭据**失效（要重登 CAS）。
var ErrCredentialRejected = errors.New("jiaowu: 学校认证凭据已失效，需要重新登录学校统一身份认证")

// ValidateLoginRequest 校验 POST /school/login 的请求体。
func ValidateLoginRequest(in loginRequest) error {
	code := strings.TrimSpace(in.Code)
	if code == "" {
		return fmt.Errorf("缺少验证码 code")
	}
	if len(code) > maxLoginCodeLen {
		return fmt.Errorf("code 超过 %d 字符", maxLoginCodeLen)
	}
	uuid := strings.TrimSpace(in.UUID)
	if uuid == "" {
		return fmt.Errorf("缺少验证码标识 uuid")
	}
	if len(uuid) > maxLoginUUIDLen {
		return fmt.Errorf("uuid 超过 %d 字符", maxLoginUUIDLen)
	}
	return nil
}

// IssuedCookie 是客户端打直连教务地址时要带的一枚会话 cookie。
//
// 值只出现在给已认证本人的响应里。调用方不得把它写入日志或审计。
type IssuedCookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SessionIssuer 用已保管的 go-admin-tgt 建立教务会话，返回会话 cookie。
//
// 不抓业务页。错误文本可能含凭据前缀，调用方不得把 err.Error() 写入日志或响应。
type SessionIssuer interface {
	IssueSession(ctx context.Context, userID string) ([]IssuedCookie, error)
}

// TGTRefresher 让 jiaowu 子域能把续期委托给持有整套凭据的实现，而不必自己拼请求。
type TGTRefresher interface {
	RefreshTGT(ctx context.Context, userID string) (string, error)
}

// JiaowuSTIssuer 用已保管的 go-admin-tgt 换出教务 service ticket。
//
// 经 WebVPN 编码域取需登录页时，需要先拿 st 回投编码后的 caslogin.asp
// 三跳，在网关服务端建立教务登录态（客户端零 cookie，见 FetchViaWebVPN）。
// tgt 由 POST /identity/login 保管，必然存在；取不到即真实故障。
//
// 错误文本可能带凭据前缀，调用方不得写入日志或 HTTP 响应。
type JiaowuSTIssuer interface {
	IssueJiaowuST(ctx context.Context, userID string) (string, error)
}

// FetchAccountSTIssuer 用「取数账号」的整套 auth 域 cookie 换出教务 st。
// 与 JiaowuSTIssuer 的区别：不按用户保管、不读写 TGTManager，凭据来自池。
// 错误文本可能带凭据前缀，调用方不得写入日志或 HTTP 响应。
type FetchAccountSTIssuer interface {
	IssueSTWithCredential(ctx context.Context, cookieHeader string) (string, error)
}

const semesterSpreadDays = 7 // 偏移范围 0..7 天

// stableDataTypes 是「一学期内不变」的数据类型集合（选项1 的 6 类）。
// 其它类型（exam/notice/...）仍走 dataTypeSpec 里的 TTL 新鲜度窗口。
var stableDataTypes = map[DataType]bool{
	DataTypeCourse:   true,
	DataTypeScore:    true,
	DataTypeProgress: true,
	DataTypeRank:     true,
	DataTypePlan:     true,
	DataTypePersonal: true,
}

// IsStableDataType 判断是否为「学期末失效」的稳定类。
func IsStableDataType(dt DataType) bool { return stableDataTypes[dt] }

// semesterEnds 是解析后的学期末切换日（月-日），按一年中的顺序不重要——
// 计算时取「在基准时间之后、最近的那一个」。
type semesterEnd struct {
	month time.Month
	day   int
}

// parseSemesterEndDates 解析 "07-10,01-10" 形式。空串用默认值。
// 非法项直接忽略；全部非法时回落到默认值（宁可用默认，也不要让缓存永不失效）。
func parseSemesterEndDates(raw string) []semesterEnd {
	if strings.TrimSpace(raw) == "" {
		raw = "07-10,01-10"
	}
	var out []semesterEnd
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		segs := strings.Split(part, "-")
		if len(segs) != 2 {
			continue
		}
		m, err1 := strconv.Atoi(segs[0])
		d, err2 := strconv.Atoi(segs[1])
		if err1 != nil || err2 != nil || m < 1 || m > 12 || d < 1 || d > 31 {
			continue
		}
		out = append(out, semesterEnd{month: time.Month(m), day: d})
	}
	if len(out) == 0 {
		out = []semesterEnd{{month: 7, day: 10}, {month: 1, day: 10}}
	}
	return out
}

// userOffsetDays 用 userID 哈希算出 0..7 天的固定偏移。
// 同一用户总是同一偏移（无状态、可预测、不随重启变化），不同用户摊开分布。
func userOffsetDays(userID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return int(h.Sum32() % (semesterSpreadDays + 1))
}

// nextSemesterEnd 返回 strictlyAfter 之后（含当天的 00:00 之后）最近的一个学期末时刻。
//
// **用业务时区构造而不是 t 的时区**：调用方传进来的 t 通常来自数据库
// （timestamptz 读出来是 UTC 位置），若沿用 t.Location()，「07-10 零点」
// 就成了 UTC 零点 = 东八区 8 点，学生在切换日 00:00–08:00 仍命中上学期缓存。
//
// 学期边界是业务语义（学校的日历），与学生数据存储时区无关。
func nextSemesterEnd(t time.Time, ends []semesterEnd) time.Time {
	loc := biztime.Zone
	year := t.Year()
	var best time.Time
	for _, e := range ends {
		candidate := time.Date(year, e.month, e.day, 0, 0, 0, 0, loc)

		if !candidate.After(t) {
			candidate = time.Date(year+1, e.month, e.day, 0, 0, 0, 0, loc)
		}
		if best.IsZero() || candidate.Before(best) {
			best = candidate
		}
	}
	return best
}

// stableCacheExpired 判断稳定类缓存是否到了「学期末 + 用户偏移」失效点。
//
// 逻辑：以 FetchedAt 为基准找到它写入后遇到的第一个学期末，再加 userID 偏移天数；
// 当前时间 now 越过这个点即判过期（触发 cache_miss）。
//
// 为什么以 FetchedAt 而不是 now 找学期末：一份缓存属于它写入的那个学期，
// 应当在「那个学期的期末」失效；用 now 会在跨学期后永远指向下一个期末、永不失效。
func stableCacheExpired(now, fetchedAt time.Time, userID string, ends []semesterEnd) bool {
	if len(ends) == 0 {
		return false
	}
	if fetchedAt.After(now) {
		fetchedAt = now
	}
	endTime := nextSemesterEndStrictlyAfter(fetchedAt, ends)
	expireAt := endTime.Add(time.Duration(userOffsetDays(userID)) * 24 * time.Hour)
	return !now.Before(expireAt)
}

// nextSemesterEndStrictlyAfter 与 nextSemesterEnd 相同语义，单独命名强调
// 「找 fetchedAt 之后的第一个学期末」。fetchedAt 正好等于某学期末 00:00 时取下一个。
func nextSemesterEndStrictlyAfter(t time.Time, ends []semesterEnd) time.Time {
	return nextSemesterEnd(t, ends)
}

// DataType 是教务回传数据的类型标识。
//
// 它是**受控词表**：只有下面 15 个常量合法。任何来自 URL 的字符串都必须先过
// ParseDataType，未知名一律拒绝，绝不把用户输入直接当缓存键的一段拼进去。
type DataType string

const (
	DataTypeCourse          DataType = "course"          // 课表
	DataTypeScore           DataType = "score"           // 成绩
	DataTypeExam            DataType = "exam"            // 考试安排
	DataTypeProgress        DataType = "progress"        // 学业进度
	DataTypeRank            DataType = "rank"            // 加权排名
	DataTypePlan            DataType = "plan"            // 培养方案
	DataTypePersonal        DataType = "personal"        // 学籍信息
	DataTypeNotice          DataType = "notice"          // 教学通知 + 竞赛通知（合并视图）
	DataTypeTeachingNotice  DataType = "teachingNotice"  // 仅教学通知
	DataTypeCompetition     DataType = "competition"     // 仅竞赛通知
	DataTypeClassroomInfo   DataType = "classroomInfo"   // 教室搜索列表
	DataTypeTeacherInfo     DataType = "teacherInfo"     // 教师信息
	DataTypeTeacherCourse   DataType = "teacherCourse"   // 教师课表
	DataTypeClassroomCourse DataType = "classroomCourse" // 教室课表
	DataTypeKaike           DataType = "kaike"           // 开课目录
	// —— 成绩扩展范围（2026-12-08 实测抓取，见 docs/tech/契约-教务成绩七范围实测.md）——
	// 原有 score 已覆盖「全部成绩」(sear_ch_all.asp)、rank 已覆盖「有效必修加权排名」
	// (zytongbf.asp)。这里只补其余五个，**不重命名旧 id**（不向后兼容纪律）。
	DataTypeScoreValidCredit  DataType = "scoreValidCredit"  // 有效学分成绩 sear_ch_xf.asp
	DataTypeScoreInnovation   DataType = "scoreInnovation"   // 创新创业折算成绩 shsj_cj.asp
	DataTypeScorePersonal     DataType = "scorePersonal"     // 个人成绩单 bchengjike.asp
	DataTypeRankAll           DataType = "rankAll"           // 全部成绩加权排名 zytongall.asp
	DataTypeRankFirstRequired DataType = "rankFirstRequired" // 初修必修加权排名 zytong_cx.asp
	// —— 评教（2026-11-23）——
	// 与其他 15 类不同，评教**不走缓存**（见 ttlNone 的说明），
	// 且提交是**写操作**。两者的地址都由后端产出、由客户端自己发请求。
	DataTypeEvaluation       DataType = "evaluation"       // 评教待评列表
	DataTypeEvaluationSubmit DataType = "evaluationSubmit" // 评教提交地址（只给地址）

	// —— 选课 / 退课（2027-01-01 实测抓取，见 docs/tech/实测-教务选退课页面契约.md）——
	//
	// 读：开课目录(预选)、开课目录(选课)分类页、开课目录(选课)课程列表、
	//     选课情况(退课)、退课申请一览表；写：选课提交、退课申请提交。
	//
	// **选课/预选列表页里的操作 token（kai / temp / bianhao）每次请求都变**
	// （2027-01-01 同一会话连取两次实测），所以开课目录(选课)/(预选) 只给配方、
	// 不缓存也不回填：客户端取到列表后必须立刻用同一份页面里的 token 发起选课/预选，
	// 拿缓存里的旧 token 去提交会 500。选课情况(退课) 的 id 与退课申请列表则稳定，
	// 仍走「前端回填 + 缓存」。
	DataTypeKaikeYuxuan     DataType = "kaikeYuxuan"     // 开课目录(预选)（只给配方）
	DataTypeKaikeCategories DataType = "kaikeCategories" // 开课目录(选课) 分类页（只给配方）
	DataTypeKaikeSelect     DataType = "kaikeSelect"     // 开课目录(选课) 课程列表（只给配方）
	DataTypeXuanKeShow      DataType = "xuankeshow"      // 选课情况(退课)（回填 + 缓存）
	DataTypeShenQingList    DataType = "shenqinglist"    // 退课申请一览表（回填 + 缓存）
	DataTypeXuanKe          DataType = "xuanKe"          // 选课提交（写，只给配方）
	DataTypeTuiKe           DataType = "tuiKe"           // 退课申请提交（写，只给配方）

	// —— 预选补充（2027-01-02 实测：预选通常挂在「下一学期」，实测时当前 2026-2027-1、
	// 预选在 2026-2027-2；学期**不要写死**，先取 xueqiList 页面（xqzt.asp 学期列表，
	// 按学期倒序、当前学期行有「此学期已设置为当前状态」备注）算下一学期 = 当前学期行的上一行，
	// 再用 xueqiSwitch 把教务会话的「当前学期」切过去（切换成功回 alert「操作提示：你已成功更换到 X 学期！」）。
	// 否则 kaike_yuxuan.asp 只会回 alert「…未对你开通预选权限!」；用完要切回原当前学期）——
	DataTypeXueqiList       DataType = "xueqiList"       // 学期列表（读，只给配方；用于推导当前/下一学期）
	DataTypeXueqiSwitch     DataType = "xueqiSwitch"     // 切换当前学期（GET，写会话状态，只给配方）
	DataTypeXuanYuxuan      DataType = "xuanYuxuan"      // 预选提交（写，只给配方）
	DataTypeXuanYuxuanClear DataType = "xuanYuxuanClear" // 清空全部预选（写，只给配方）
	DataTypeXuanYuxuanSave  DataType = "xuanYuxuanSave"  // 预选已选课程的「点击确认选课」（写，只给配方）

	// —— 选择是否订购教材（写）：2027-01-02 实测。选课期的选课情况(退课) 页每行是
	// <form name="jcup" id="jcup<id>"> 包着 <select name="jiaocai" onchange="jcup<id>.submit()">（选项 是/否）
	// + hidden input[name=id]。onchange 提交 = GET xuankeshow.asp?title_id1=3&id=<id>&jiaocai=<是|否>；
	// jiaocai 必须 GBK 编码（UTF-8 会被判「参数jiaocai的输入值…不符合系统输入规则」）。
	// jiaocai=否 = 不需要教材 / 退教材，jiaocai=是 = 需要教材。选课结束后该列退化成纯文本 是/否（不可选）。
	// 教材邮寄地址表单（form_jcdz）始终未在页面出现。
	DataTypeJiaoCai DataType = "jiaoCai" // 选择是否订购教材（写，只给配方）
)

// TTL 分组。取值依据 #32 决议：
//   - 高频变化（通知类）10 分钟
//   - 中频（考试安排）30 分钟
//   - 低频/稳定（其余 11 类）1 小时
//
// 注意这**不是**旧仓客户端 staleTime 的照搬：那个语义是「多久后重取、仍可读旧值」，
// 而服务端 TTL 是「多久后缓存消失、变 cache_miss」（#32 明确纠正过）。
const (
	ttlHighFrequency = 10 * time.Minute
	ttlMedium        = 30 * time.Minute
	ttlStable        = time.Hour
	// ttlNone 表示**不缓存**。
	//
	// 为什么需要这个值而不是「用 0 兜底」： 在既有代码里意味着
	// 「没配 TTL」，而 TTL() 对未知类型返回 ttlStable 兜底。若评教也用 0，
	// 它会静默落进「一小时缓存」——而评教数据每提交一次就变，
	// 缓存会让用户看到「已评价」却还能再评，或反之。
	// 用一个显式的负数把「明确不缓存」与「未配置」区分开。
	ttlNone = time.Duration(-1)
)

// dataTypeSpec 是每个数据类型的静态规格。
type dataTypeSpec struct {
	ttl time.Duration
	// shape 记录顶层形状，供 schema 与文档对齐；也用于「这个类型是不是数组」的快速判断。
	shape dataShape
}

// dataShape 是 payload 的顶层形状。
//
// #41 查明 15 类不是同一种形状，分三种：
//   - 数组：8 类（course/score/exam/progress/notice/teachingNotice/competition/classroomInfo）
//   - 单对象：3 类（rank/personal/teacherInfo），可为 null
//   - 包装对象：4 类（plan/kaike/teacherCourse/classroomCourse）
type dataShape int

const (
	shapeArray dataShape = iota
	shapeObject
	shapeWrapper
)

// dataTypeSpecs 是受控词表的权威表。增删数据类型必须同步改这里 + schema/*.json。
var dataTypeSpecs = map[DataType]dataTypeSpec{
	DataTypeCourse:          {ttl: ttlStable, shape: shapeArray},
	DataTypeScore:           {ttl: ttlStable, shape: shapeArray},
	DataTypeExam:            {ttl: ttlMedium, shape: shapeArray},
	DataTypeProgress:        {ttl: ttlStable, shape: shapeArray},
	DataTypeRank:            {ttl: ttlStable, shape: shapeObject},
	DataTypePlan:            {ttl: ttlStable, shape: shapeWrapper},
	DataTypePersonal:        {ttl: ttlStable, shape: shapeObject},
	DataTypeNotice:          {ttl: ttlHighFrequency, shape: shapeArray},
	DataTypeTeachingNotice:  {ttl: ttlHighFrequency, shape: shapeArray},
	DataTypeCompetition:     {ttl: ttlHighFrequency, shape: shapeArray},
	DataTypeClassroomInfo:   {ttl: ttlStable, shape: shapeArray},
	DataTypeTeacherInfo:     {ttl: ttlStable, shape: shapeObject},
	DataTypeTeacherCourse:   {ttl: ttlStable, shape: shapeWrapper},
	DataTypeClassroomCourse: {ttl: ttlStable, shape: shapeWrapper},
	DataTypeKaike:           {ttl: ttlStable, shape: shapeWrapper},

	DataTypeScoreValidCredit:  {ttl: ttlStable, shape: shapeArray},
	DataTypeScoreInnovation:   {ttl: ttlStable, shape: shapeArray},
	DataTypeScorePersonal:     {ttl: ttlStable, shape: shapeObject},
	DataTypeRankAll:           {ttl: ttlStable, shape: shapeObject},
	DataTypeRankFirstRequired: {ttl: ttlStable, shape: shapeObject},

	DataTypeEvaluation:       {ttl: ttlNone, shape: shapeObject},
	DataTypeEvaluationSubmit: {ttl: ttlNone, shape: shapeObject},

	// 选课 / 退课（2027-01-01 实测）
	DataTypeKaikeYuxuan:     {ttl: ttlNone, shape: shapeWrapper},
	DataTypeKaikeCategories: {ttl: ttlNone, shape: shapeWrapper},
	DataTypeKaikeSelect:     {ttl: ttlNone, shape: shapeWrapper},
	DataTypeXuanKeShow:      {ttl: ttlHighFrequency, shape: shapeArray},
	DataTypeShenQingList:    {ttl: ttlHighFrequency, shape: shapeArray},
	DataTypeXuanKe:          {ttl: ttlNone, shape: shapeObject},
	DataTypeTuiKe:           {ttl: ttlNone, shape: shapeObject},

	// 预选补充（2027-01-02 实测）
	DataTypeXueqiList:       {ttl: ttlNone, shape: shapeWrapper},
	DataTypeXueqiSwitch:     {ttl: ttlNone, shape: shapeObject},
	DataTypeXuanYuxuan:      {ttl: ttlNone, shape: shapeObject},
	DataTypeXuanYuxuanClear: {ttl: ttlNone, shape: shapeObject},
	DataTypeXuanYuxuanSave:  {ttl: ttlNone, shape: shapeObject},

	// 选择是否订购教材（2027-01-02 实测）
	DataTypeJiaoCai: {ttl: ttlNone, shape: shapeObject},
}

// ParseDataType 把外部字符串解析成受控的 DataType。
// 未知名字（含大小写不符、空串、疑似注入）一律返回 false，绝不宽容匹配。
func ParseDataType(s string) (DataType, bool) {
	dt := DataType(s)
	spec, ok := dataTypeSpecs[dt]
	if !ok {
		return "", false
	}
	_ = spec
	return dt, true
}

// TTL 返回该数据类型的缓存存活时间。
func (d DataType) TTL() time.Duration {
	if spec, ok := dataTypeSpecs[d]; ok {
		return spec.ttl
	}

	return ttlStable
}

// Shape 返回 payload 的顶层形状。
func (d DataType) Shape() dataShape {
	if spec, ok := dataTypeSpecs[d]; ok {
		return spec.shape
	}
	return shapeArray
}

// IsCachedDataType 判断某类型是否走缓存（因而需要回传 schema）。
//
// 判据是 TTL：ttlNone 即「不缓存」。目前只有评教两个类型属于此类——
// 它们只下发地址、由客户端自己发请求，从不经回传通道。
//
// 为什么不手写例外表：例外表会随类型增加而漏，而 TTL 是本来就有的单一事实源。
func IsCachedDataType(d DataType) bool {
	spec, ok := dataTypeSpecs[d]
	if !ok {
		return false
	}
	return spec.ttl > 0
}

// KnownDataTypes 返回全部合法类型名。
//
// 以前这里是手写的 15 个常量清单，加新类型时容易漏同步——2026-12-08 补成绩
// 五范围时就真漏了：配方与 schema 都加好了，但 `ParseDataType` 走的是本函数，
// 新类型仍被判为未知，整条链路静默失效（被 TestSchemaValidator_AllDataTypesCompiled 抓到）。
// 所以改为**以 dataTypeSpecs 为准**，手写清单只负责顺序，遗漏项兜底追加。
func KnownDataTypes() []DataType {
	ordered := []DataType{
		DataTypeCourse, DataTypeScore, DataTypeExam, DataTypeProgress, DataTypeRank,
		DataTypePlan, DataTypePersonal, DataTypeNotice, DataTypeTeachingNotice,
		DataTypeCompetition, DataTypeClassroomInfo, DataTypeTeacherInfo,
		DataTypeTeacherCourse, DataTypeClassroomCourse, DataTypeKaike,

		DataTypeScoreValidCredit, DataTypeScoreInnovation, DataTypeScorePersonal,
		DataTypeRankAll, DataTypeRankFirstRequired,

		DataTypeEvaluation, DataTypeEvaluationSubmit,

		DataTypeKaikeYuxuan, DataTypeKaikeCategories, DataTypeKaikeSelect,
		DataTypeXuanKeShow, DataTypeShenQingList, DataTypeXuanKe, DataTypeTuiKe,

		DataTypeXueqiList, DataTypeXueqiSwitch, DataTypeXuanYuxuan, DataTypeXuanYuxuanClear, DataTypeXuanYuxuanSave,

		DataTypeJiaoCai,
	}

	seen := make(map[DataType]bool, len(dataTypeSpecs))
	all := make([]DataType, 0, len(dataTypeSpecs))
	for _, d := range ordered {
		if _, ok := dataTypeSpecs[d]; ok && !seen[d] {
			seen[d] = true
			all = append(all, d)
		}
	}

	for d := range dataTypeSpecs {
		if !seen[d] {
			all = append(all, d)
		}
	}
	return all
}
