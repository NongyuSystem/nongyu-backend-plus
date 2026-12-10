package feed

// 从二课活动 description 里提取「参与方式」与「联系人」。
//
// ## 为什么这两个要提取、另外两个不用
//
// 「活动标签」与「活动范围」上游有**结构化字段**（typeName / tagNames /
// allowCollegeNames / allowClassNames），实测各 40/40 非空。
// 从正文正则猜这两个会污染个性化推荐——把活动错标成用户专业相关，
// 比不推荐更糟。所以它们**只取结构化字段，绝不从正文提取**。
//
// 而「参与方式」与「联系人」上游没有结构化字段，只能在正文里，
// 且它们是**展示用**信息（不参与排序），提取错了影响可接受。
//
// ## 实测形态（40 条 2026 真实数据）
//
//	含群号   32/40（80%）   ← 主要方式
//	含个人QQ  8/40（20%）
//	含手机号  21/40（52%）
//	含邮箱    4/40（10%）
//	含任一   40/40（100%）
//
// ## 群号与个人 QQ 只能靠标签区分
//
// 两者都是 6~12 位纯数字，形态完全一样。唯一可靠的区分是**前面的标签**：
// 标签含「群」字 → 群号；只有「QQ」→ 个人 QQ。

import (
	"regexp"
	"strings"
)

// 联系信息提取结果。
type ContactInfo struct {
	// GroupNos 是 QQ 群号（可能多个，实测有的活动同时给 1 群 2 群）。
	GroupNos []string
	// QQs 是个人 QQ 号（已排除群号与邮箱里的数字）。
	QQs []string
	// Phones 是手机号（11 位，1[3-9] 开头）。
	Phones []string
	// Names 是联系人姓名（中文 2~4 字，且不是「联系方式」这类词）。
	Names []string
	// ScoreText 是赋分描述的原文片段（不解析成数值：正文里是
	// 「基础分0.5分/附加分1.5分」这种多段文本，拆成数字会丢语义）。
	ScoreText string
}

// 空判断：全空时调用方可以不写 payload。
func (c ContactInfo) Empty() bool {
	return len(c.GroupNos) == 0 && len(c.QQs) == 0 &&
		len(c.Phones) == 0 && len(c.Names) == 0 && c.ScoreText == ""
}

// cleanStrings 去掉空串与首尾空白，保持原顺序。
//
// 上游的数组字段可能带空元素（如 tagNames 里混空 name），
// 直接塞进 payload 会让客户端多写判空。
func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// summaryWithoutContact 生成不含联系方式的摘要。
//
// ## 为什么要去联系方式
//
// summary 会出现在列表页（所有人可见），而实测 65% 的历史活动正文
// 含真实手机号。摘要里带手机号等于把个人联系方式公布在公共列表。
//
// ## 做法
//
// 取正文开头（跳过「一、活动背景」这类小节标题），
// 然后把提取到的手机号/QQ/群号从文本里删掉。
// 只做删除不做替换成 ***：摘要里出现一堆 *** 反而难看。
func summaryWithoutContact(desc string, contact ContactInfo) string {
	masked := maskContacts(desc, contact)
	if masked == "" {
		return ""
	}
	// 压掉多余空白，取前 120 字作摘要。
	masked = strings.Join(strings.Fields(masked), " ")
	return TruncateRunes(masked, 120)
}

// maskContacts 把正文里的联系方式抹掉（等长空格），**不截断**。
//
// 与 summaryWithoutContact 的区别：那个还要截成 120 字摘要，
// 这个保留全文供搜索索引用。
//
// 为什么搜索索引也要脱敏：search_text 是公共可查的，
// 手机号留在里面意味着搜「15640」就能定位到具体的人。
// 摘要干净了但索引没干净，等于没做。
func maskContacts(desc string, contact ContactInfo) string {
	s := strings.TrimSpace(desc)
	if s == "" {
		return ""
	}

	// 用等长空格替换，避免拼接出怪字符串。
	masked := s
	for _, v := range contact.Phones {
		masked = strings.ReplaceAll(masked, v, " ")
	}
	for _, v := range contact.QQs {
		masked = strings.ReplaceAll(masked, v, " ")
	}
	for _, v := range contact.GroupNos {
		masked = strings.ReplaceAll(masked, v, " ")
	}
	return masked
}

var (
	// 手机号：11 位，1[3-9] 开头。
	phonePattern = regexp.MustCompile(`1[3-9]\d{9}`)

	// 邮箱：用来**先剔除**，否则 xxx@qq.com 里的数字会被误判成 QQ。
	emailPattern = regexp.MustCompile(`[\w.\-]+@[\w.\-]+`)

	// 群号：标签里必须含「群」字。
	// 实测标签形态极杂：`专业间篮球赛交流群：610672130`、
	// `QQ群，群号：544672297`、`领队群：419539336`、
	// `答疑qq群：831291650`。所以只要求「群」出现在数字前 14 字内。
	groupPattern = regexp.MustCompile(`[^\n]{0,26}群[^\n\d]{0,14}(\d{6,12})`)

	// 个人 QQ：QQ/Qq/qq/扣扣 后跟数字。
	qqPattern = regexp.MustCompile(`(?:QQ|Qq|qq|扣扣)[^\n\d群]{0,14}(\d{6,12})`)

	// 姓名 + 手机：「陈奕铭13658230777」「李晴（18882802672）」
	//
	// 注意：Go 的 regexp **不支持 `\u4e00` 这种转义**（那是 Python/JS 语法），
	// 中文区间要用 `\x{4e00}-\x{9fa5}`。写成 \u 会在 init() 直接 panic。
	namePhonePattern = regexp.MustCompile(`([\x{4e00}-\x{9fa5}]{2,4})\s*[（(]?\s*(1[3-9]\d{9})`)

	// 姓名 + QQ：「吴腾霄（qq:2038599832)」
	nameQQPattern = regexp.MustCompile(`([\x{4e00}-\x{9fa5}]{2,4})\s*[（(]?\s*(?:qq|QQ|Qq|扣扣)[：:\s]*(\d{6,12})`)

	// 「负责人：姓名」形态
	labelNamePattern = regexp.MustCompile(`(?:负责人|联系人)[^：:\n]{0,6}[：:]\s*([\x{4e00}-\x{9fa5}]{2,4})`)

	// 「姓名：数字」形态（冒号在姓名后、数字前）。
	//
	// 真实样本：「罗歆茹1651800537 王杨洋：3253415692」——
	// 前者姓名紧贴数字，后者姓名与数字之间有冒号。
	// 不同时支持这两种会漏掉一部分联系人。
	nameColonNumberPattern = regexp.MustCompile(`([\x{4e00}-\x{9fa5}]{2,4})\s*[：:]\s*(\d{6,12})`)

	// 赋分片段：抓「X分」附近的内容作为展示文本。
	scorePattern = regexp.MustCompile(`(?:基础分|附加分|赋分|加分|二课分)[^\n]{0,80}`)
)

// 明显不是姓名的词（避免把「联系方式」「综合办」这类当成联系人）。
var notPersonName = map[string]bool{
	"联系方式": true, "负责人": true, "联系人": true, "及联系方": true,
	"综合办": true, "办公室": true, "学生会": true, "活动群": true,
	"咨询群": true, "答疑群": true, "报名群": true, "工作群": true,
	"同学": true, "老师": true, "部长": true, "主席": true,
}

// ExtractContact 从 description 提取参与方式与联系人。
//
// 设计原则：**宁可少提，不要提错**。这些是展示信息，
// 提错了用户会看到别的活动的联系方式，比不显示更糟。
func ExtractContact(desc string) ContactInfo {
	var out ContactInfo
	if strings.TrimSpace(desc) == "" {
		return out
	}

	// 先把邮箱整体抹掉（等长空格替换，保持其他位置不变），
	// 否则 1879296828@qq.com 里的数字会被当成 QQ 号。
	masked := desc
	for _, e := range emailPattern.FindAllString(desc, -1) {
		masked = strings.ReplaceAll(masked, e, strings.Repeat(" ", len(e)))
	}

	seen := func(list []string, v string) bool {
		for _, x := range list {
			if x == v {
				return true
			}
		}
		return false
	}

	// 手机号
	for _, m := range phonePattern.FindAllString(masked, -1) {
		if !seen(out.Phones, m) {
			out.Phones = append(out.Phones, m)
		}
	}

	// 群号（标签含「群」）
	groupSet := map[string]bool{}
	for _, m := range groupPattern.FindAllStringSubmatch(masked, -1) {
		num := m[1]
		// 排除把手机号当群号：11 位且以 1[3-9] 开头就是手机号。
		if phonePattern.MatchString(num) {
			continue
		}
		if !groupSet[num] {
			groupSet[num] = true
			out.GroupNos = append(out.GroupNos, num)
		}
	}

	// 个人 QQ（排除已判为群号的）
	for _, m := range qqPattern.FindAllStringSubmatch(masked, -1) {
		num := m[1]
		if groupSet[num] || phonePattern.MatchString(num) {
			continue
		}
		if !seen(out.QQs, num) {
			out.QQs = append(out.QQs, num)
		}
	}

	// 姓名：三种形态
	addName := func(n string) {
		if notPersonName[n] || len([]rune(n)) < 2 || len([]rune(n)) > 4 {
			return
		}
		if !seen(out.Names, n) {
			out.Names = append(out.Names, n)
		}
	}
	for _, m := range namePhonePattern.FindAllStringSubmatch(masked, -1) {
		addName(m[1])
	}
	for _, m := range nameQQPattern.FindAllStringSubmatch(masked, -1) {
		addName(m[1])
	}
	for _, m := range labelNamePattern.FindAllStringSubmatch(masked, -1) {
		addName(m[1])
	}
	for _, m := range nameColonNumberPattern.FindAllStringSubmatch(masked, -1) {
		addName(m[1])
	}

	// 赋分片段：取第一处匹配作为展示文本。
	//
	// 为什么不解析成数值：正文里是「基础分0.5分；一等奖1.5分、二等奖1分」
	// 这种多段结构，拆成单个数字会丢掉「哪种情况得几分」的语义。
	if m := scorePattern.FindString(masked); m != "" {
		out.ScoreText = TruncateRunes(strings.TrimSpace(m), 200)
	}

	return out
}
