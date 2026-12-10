package feed

// 二课帖的回灌入口（客户端抓完、后端只做入库）。
//
// ## 为什么是「客户端回灌」而不是后端抓
//
// 仓内既有决策（docs/tech/决策-二课范围切分与OutOfScope.md:89）：
// PU 的 x-access-token 由客户端在 i川农 WebView 登录后获得，后端不代持凭据、
// 不用账密登录。因此后端只接收客户端**已解析好**的数据并入库。
//
// ## 为什么收结构化字段而不是原始 JSON
//
// 客户端提交的是「活动」的语义字段（id/title/时间/地点），不是上游原始响应体。
// 理由：
//   - 上游响应形状会变（实测就变了：路径多 user/ 前缀、时间格式带 .0），
//     把原始体塞给后端意味着「解析规则」也要跟着上游漂移散落在后端；
//   - 解析规则属于客户端侧（它已经在做取数），后端只做**入库与分层**。
//
// 代价是客户端要做字段映射。这是有意的分工：谁抓谁解析。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 回灌相关错误。
var (
	// ErrInvalidActivity 表示客户端提交的活动字段不合法。
	ErrInvalidActivity = errors.New("feed: 活动数据非法")
	// ErrTooManyActivities 单次提交条数超限。
	ErrTooManyActivities = errors.New("feed: 单次提交活动过多")
)

// maxActivitiesPerSubmit 是单次回灌上限。
//
// 二课 actList 单页固定 20 条（实测），这里留足余量同时挡住滥用。
const maxActivitiesPerSubmit = 200

// ActivityInput 是客户端提交的一条二课活动。
//
// 字段与实测的上游 actList 一一对应，**类型按实测定死**：
//   - upstreamID 是 string（上游 `id` 就是字符串，如 "100000532"）；
//   - 时间原样传上游字符串（如 "2018-04-19 23:30:00.0"），由后端用
//     ParseActTime 统一解析——这样「格式」这件事只有一个权威实现。
type ActivityInput struct {
	// UpstreamID 是上游 `id` 字段原值。
	//
	// **必须用字符串接收**：两个接口的 id 类型不一致——
	//   - 老 getActivityByName：string（"100000532"）
	//   - 新 getUserSchoolActList：int（100388982）
	// 用 string 一处统一，客户端把数字转成字符串即可，
	// 转换规则（能否转、溢出怎么办）留在后端一处实现。
	UpstreamID string `json:"id"`

	Title       string `json:"title"`
	Description string `json:"description"`
	CoverURL    string `json:"logo"`
	Addr        string `json:"addr"`

	// 时间字段：原样传上游字符串，后端统一解析。
	//
	// 两个接口的格式不同（老带 .0 后缀、新不带），ParseActTime 两种都认。
	SignupStartTime string `json:"signupStartTime"`
	SignupEndTime   string `json:"signupEndTime"`
	StartTime       string `json:"startTime"`
	EndTime         string `json:"endTime"`

	// RealPeriod 是学时分值，上游是字符串（如 "0.50"）。
	//
	// 注意：新接口的活动在结算前 realPeriod 恒为 "0.0"，
	// 所以**赋分不能只靠这个字段**，还要从 description 提取细则。
	RealPeriod string `json:"realPeriod"`

	// StatusName 是中文状态（"报名中"/"进行中"/"待发学时"）。
	//
	// 新接口的 status 是数字码（"1204"），必须配 statusName 才有意义；
	// 老接口的 status 直接是中文。两个都存会重复，这里统一用中文。
	StatusName string `json:"statusName"`

	// ── 以下为个性化推荐用的结构化字段（新接口独有）────────────
	//
	// 这些字段**必须原样来自上游**，不允许从正文正则猜：
	// 猜错会污染推荐（比如把无关活动标成用户专业相关）。

	// TypeName 是活动类型，上游闭集（实测 8 类）：
	// 思想引领 / 文化艺术活动 / 德育（志愿公益）/ 学业成长类 /
	// 劳动教育 / 文艺演出或讲座 / 体育活动（新）/ 创新创业类
	TypeName string `json:"typeName"`

	// TagNames 是自定义标签（上游是对象数组，客户端只传 name）。
	TagNames []string `json:"tagNames"`

	// AllowCollegeNames 是活动限定的学院范围（空表示不限）。
	AllowCollegeNames []string `json:"allowCollegeNames"`
	// AllowClassNames 是活动限定的年级/班级范围（空表示不限）。
	//
	// **实测值是年级而不是班级名**：真实数据里是
	// `["2026","2025","2024","2023"]` 这种四位年份。
	// 按「班级名」理解会误判（把年级当班级去做匹配）。
	// 所以用这个字段做个性化推荐时，应按「年级」语义比较。
	AllowClassNames []string `json:"allowClassNames"`

	// GroupName 是活动所属部落/组织（如「草业科技学院」）。
	GroupName string `json:"groupName"`
	// GID 是部落 id，可用于后续按组织过滤。
	GID string `json:"gid"`
}

// SubmitActivitiesResult 是回灌结果。
type SubmitActivitiesResult struct {
	// Accepted 成功**新增**的条数。
	Accepted int `json:"accepted"`
	// Duplicated 已存在、被忽略的条数（内容一字未改）。
	//
	// 与 Accepted 分开而不是合成一个「成功数」：客户端需要知道
	// 哪些是新增、哪些是别人已经提交过的。重复不代表失败——
	// 多人同时浏览同一个活动是常态。
	Duplicated int `json:"duplicated"`
	// Skipped 因字段不合法被跳过的条数。
	//
	// **不整体失败**：单条脏数据不该让整批回灌失败——
	// 否则客户端会反复重传同一批，永远卡在那一条上。
	Skipped int `json:"skipped"`
	// Reasons 记前若干条跳过原因，便于客户端排查。
	Reasons []string `json:"reasons,omitempty"`
}

// SubmitActivities 把客户端解析好的二课活动批量入流。
//
// ## 防污染的三条约束（维护者 2026-12-10 拍板）
//
//  1. **必须带有效回灌票据**：票据由 cacheMiss 下发，绑定签发者与 dataType，
//     严格一次性。校验在 SubmitActivitiesWithTicket 里做，本函数是它的内核。
//  2. **只新增、不覆盖**：同 upstream id 重复提交一律忽略（用 InsertOnly）。
//     谁先写入谁定内容，后手无法改写已有条目。
//  3. **记录来源**：每行记 first_submitted_by / via，并累加 conflict_count，
//     供管理员抽样核对。
//
// 参数 userID 会写进 first_submitted_by；crawler 导入时传 0。
func (s *Service) SubmitActivities(ctx context.Context, userID int64,
	via string, in []ActivityInput) (SubmitActivitiesResult, error) {
	var res SubmitActivitiesResult

	if len(in) == 0 {
		return res, nil
	}
	if len(in) > maxActivitiesPerSubmit {
		return res, fmt.Errorf("%w：%d > %d",
			ErrTooManyActivities, len(in), maxActivitiesPerSubmit)
	}

	for _, a := range in {
		if err := s.submitOneActivity(ctx, userID, via, a, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// submitOneActivity 处理单条：校验 → 转换 → 入库。
//
// 校验失败时**记 skipped 并继续**，不中断整批。
// 返回 error 只用于真正的存储层故障。
//
// userID / via 用于溯源：写进 first_submitted_by 与 first_submitted_via。
func (s *Service) submitOneActivity(ctx context.Context, userID int64, via string,
	a ActivityInput, res *SubmitActivitiesResult) error {
	skip := func(reason string) error {
		res.Skipped++
		// 只保留前 5 条原因，避免脏数据把响应撑爆。
		if len(res.Reasons) < 5 {
			res.Reasons = append(res.Reasons, reason)
		}
		return nil
	}

	idStr := strings.TrimSpace(a.UpstreamID)
	if idStr == "" {
		return skip("缺少 id")
	}
	// 上游 id 是数字字符串（实测 "100000532"）。
	// 非数字则无法转成我们的主键，跳过而不是猜。
	sid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || sid <= 0 {
		return skip("id 不是正整数：" + idStr)
	}

	title := strings.TrimSpace(a.Title)
	if title == "" {
		return skip(fmt.Sprintf("id=%s 缺少 title", idStr))
	}

	// 时间：用统一的 ParseActTime。解析失败不跳过——活动仍值得进流，
	// 只是不参与「临期加速 / 过期隐藏」的判定。
	startAt, startOK := ParseActTime(a.StartTime)
	if !startOK {
		// feed_at 需要时间；没有开始时间就无法排序，只能跳过。
		return skip(fmt.Sprintf("id=%s 的 startTime 无法解析：%q", idStr, a.StartTime))
	}

	var signupEnd *time.Time
	if ts, ok := ParseActTime(a.SignupEndTime); ok {
		signupEnd = &ts
	}

	// 活动结束时间作为 ExpiresAt：结束后不再出现在流里。
	var expiresAt *time.Time
	if ts, ok := ParseActTime(a.EndTime); ok {
		expiresAt = &ts
	}

	// ── payload 组装 ────────────────────────────────────────
	//
	// payload 里放两类东西：
	//   1. 结构化字段（原样来自上游，可靠）
	//   2. 从正文提取的参与方式与联系人（尽力而为，可能缺）
	extra := map[string]any{}

	if v := strings.TrimSpace(a.Addr); v != "" {
		extra["addr"] = v
	}
	if v := strings.TrimSpace(a.RealPeriod); v != "" {
		extra["realPeriod"] = v
	}
	// 状态用中文名：新接口 status 是数字码（"1204"），
	// 只存码对客户端无意义。
	if v := strings.TrimSpace(a.StatusName); v != "" {
		extra["statusName"] = v
	}

	// ── 个性化推荐用的范围字段（只取结构化值，不猜）─────────
	if v := strings.TrimSpace(a.TypeName); v != "" {
		extra["typeName"] = v
	}
	if tags := cleanStrings(a.TagNames); len(tags) > 0 {
		extra["tagNames"] = tags
	}

	// 范围归一化。语义无法确定时（名单里混着行政处室）
	// **跳过该条不入库**，而不是猜一个语义塞进去。
	//
	// 这是维护者明确要求的：宁可少一条数据，也不要让脏语义
	// 流到推荐里——错误的推荐比没有推荐更糟。
	scope, serr := NormalizeScope(a.AllowCollegeNames, a.AllowClassNames, KnownColleges())
	if serr != nil {
		return skip(fmt.Sprintf("id=%s 范围语义不明：%v（单位=%v）",
			idStr, serr, a.AllowCollegeNames))
	}

	// 原始名单保留给排障与将来重算；scope 给消费方直接用，
	// 避免每个消费方各写一遍语义判断。
	if colleges := cleanStrings(a.AllowCollegeNames); len(colleges) > 0 {
		extra["allowCollegeNames"] = colleges
	}
	if classes := cleanStrings(a.AllowClassNames); len(classes) > 0 {
		extra["allowClassNames"] = classes
	}
	extra["scope"] = map[string]any{
		"wholeSchool": scope.WholeSchool,
		"colleges":    scope.Colleges,
		"grades":      scope.Grades,
	}

	if v := strings.TrimSpace(a.GroupName); v != "" {
		extra["groupName"] = v
	}
	if v := strings.TrimSpace(a.GID); v != "" {
		extra["gid"] = v
	}

	// ── 从正文提取的参与方式与联系人 ────────────────────────
	contact := ExtractContact(a.Description)
	if len(contact.GroupNos) > 0 {
		extra["groupNos"] = contact.GroupNos
	}
	if len(contact.QQs) > 0 {
		extra["qqs"] = contact.QQs
	}
	if len(contact.Phones) > 0 {
		extra["phones"] = contact.Phones
	}
	if len(contact.Names) > 0 {
		extra["contactNames"] = contact.Names
	}
	// 赋分细则：realPeriod 在新接口里结算前恒为 0.0，
	// 真正的赋分说明只在正文，所以单独存一份文本。
	if contact.ScoreText != "" {
		extra["scoreText"] = contact.ScoreText
	}

	// 摘要用去掉联系方式后的正文首段：避免把手机号放进列表页展示。
	summary := summaryWithoutContact(a.Description, contact)

	// 搜索索引也必须用**脱敏后**的正文。
	//
	// 这里曾经直接用 a.Description，导致手机号进了 search_text——
	// 摘要干净了，但搜「15640」仍能检索到人。搜索索引同样是公共可查的，
	// 不是「内部字段」。
	searchBody := maskContacts(a.Description, contact)

	it, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    sid,
		Title:       title,
		Summary:     summary,
		CoverURL:    strings.TrimSpace(a.CoverURL),
		PublishedAt: startAt,
		StartAt:     startAt,
		ExpiresAt:   expiresAt,
		BodyText:    searchBody,
		SignupEndAt: signupEnd,
		Extra:       extra,
	})
	if err != nil {
		// BuildItem 的校验失败也算脏数据，跳过而不是整批失败。
		return skip(fmt.Sprintf("id=%s 构造失败：%v", idStr, err))
	}

	// 溯源字段：谁、通过什么途径把这条弄进来的。
	it.FirstSubmittedBy = userID
	it.FirstSubmittedVia = via
	it.ReviewStatus = reviewStatusPending

	// **InsertOnly 而不是 Upsert**：见 Repo.InsertOnly 的注释。
	// 一句话：回灌内容无法核实真伪，用 Upsert 会让后手能改写已有条目。
	inserted, conflicts, err := s.repo.InsertOnly(ctx, it)
	if err != nil {
		// 存储层故障：这是真故障，向上返回。
		return fmt.Errorf("feed: 写入 id=%s 失败：%w", idStr, err)
	}
	if inserted {
		res.Accepted++
	} else {
		res.Duplicated++
		// 冲突计数只记前几条，避免响应被重复项撑大。
		if len(res.Reasons) < 5 && conflicts > 0 {
			res.Reasons = append(res.Reasons,
				fmt.Sprintf("id=%s 已存在，本次忽略（累计冲突 %d 次）", idStr, conflicts))
		}
	}
	return nil
}
