// Package jiaowu 的缓存数据类型清单。
//
// 这里集中定义「回传数据的 15 个名字」与其 TTL，是整个缓存子域的唯一事实源：
// 路由白名单、schema 校验、TTL 取值、审计 Target 全部从这里读，避免四处散写。
//
// 名字取自 #41 的逐类清单（count 对账后的 15 个），不是票面早期写的 14 个：
// kaike 是第 15 个；notice 与 teachingNotice 同源但 result 形状相同，各自独立。
package jiaowu

import "time"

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
	// 成绩扩展范围：与 score 同为学期级稳定数据，形状按各页实际（课程表是数组、
	// 排名是单对象、成绩单是两栏记录数组）。
	DataTypeScoreValidCredit:  {ttl: ttlStable, shape: shapeArray},
	DataTypeScoreInnovation:   {ttl: ttlStable, shape: shapeArray},
	DataTypeScorePersonal:     {ttl: ttlStable, shape: shapeObject},
	DataTypeRankAll:           {ttl: ttlStable, shape: shapeObject},
	DataTypeRankFirstRequired: {ttl: ttlStable, shape: shapeObject},
	// 评教：不缓存（ttlNone）。shape 记 object 是因为它下发的不是业务数据，
	// 而是「地址 + 解析器 + 缺入参说明」这种取数说明。
	DataTypeEvaluation:       {ttl: ttlNone, shape: shapeObject},
	DataTypeEvaluationSubmit: {ttl: ttlNone, shape: shapeObject},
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
	// 未知类型不进入缓存路径（ParseDataType 已经拦过）；这里给保守默认值兜底。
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
		// 成绩扩展范围（2026-12-08 实测抓取）
		DataTypeScoreValidCredit, DataTypeScoreInnovation, DataTypeScorePersonal,
		DataTypeRankAll, DataTypeRankFirstRequired,
		// 评教（2026-11-23）
		DataTypeEvaluation, DataTypeEvaluationSubmit,
	}

	seen := make(map[DataType]bool, len(dataTypeSpecs))
	all := make([]DataType, 0, len(dataTypeSpecs))
	for _, d := range ordered {
		if _, ok := dataTypeSpecs[d]; ok && !seen[d] {
			seen[d] = true
			all = append(all, d)
		}
	}
	// 兜底：specs 里有但清单漏掉的，追加在末尾。
	// 新增 dataType 只会「顺序不佳」，不会「路由不认」。
	for d := range dataTypeSpecs {
		if !seen[d] {
			all = append(all, d)
		}
	}
	return all
}
