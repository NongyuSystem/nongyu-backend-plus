package feed

// 联系信息提取的测试。
//
// **样本全部来自 2026-12-10 实抓的真实 description**，不是编造的。
// 二课正文的写法极度不规范，只有用真实样本才能锁住提取行为。

import (
	"strings"
	"testing"
)

// TestExtractContactRealSamples 用真实正文验证提取。
func TestExtractContactRealSamples(t *testing.T) {
	cases := []struct {
		name    string
		desc    string
		groups  []string
		qqs     []string
		phones  []string
		names   []string
		wantMin int // 至少提取到多少类
	}{
		{
			name: "中文编号 + 群号 + 多个个人QQ + 姓名",
			desc: "一、活动背景：...六、报名方式：QQ群报名（群号：1107122728）" +
				"七、活动负责人及联系方式：综合办 吴腾霄（qq:2038599832)、 综合办 张慧仪（qq：1901494601）",
			groups: []string{"1107122728"},
			qqs:    []string{"2038599832", "1901494601"},
			names:  []string{"吴腾霄", "张慧仪"},
		},
		{
			name:   "阿拉伯编号 + 姓名紧贴手机号",
			desc:   "8.活动联系人及联系方式：陈奕铭13658230777",
			phones: []string{"13658230777"},
			names:  []string{"陈奕铭"},
		},
		{
			name:   "手机号与群号并存",
			desc:   "6.联系方式：李晴（18882802672）答疑群（1139032470）",
			groups: []string{"1139032470"},
			phones: []string{"18882802672"},
			names:  []string{"李晴"},
		},
		{
			name: "群号在句中，名字前有部门",
			desc: "报名方式：活动群（1135545208）内填写线上表单。" +
				"负责人联系方式：罗歆茹1651800537 王杨洋：3253415692",
			groups: []string{"1135545208"},
			names:  []string{"罗歆茹", "王杨洋"},
		},
		{
			name:   "只有一个群号",
			desc:   "活动群号：1062157773",
			groups: []string{"1062157773"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractContact(c.desc)

			checkSet := func(label string, want, actual []string) {
				for _, w := range want {
					found := false
					for _, a := range actual {
						if a == w {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("%s 应包含 %q，实际 %v", label, w, actual)
					}
				}
			}
			checkSet("群号", c.groups, got.GroupNos)
			checkSet("个人QQ", c.qqs, got.QQs)
			checkSet("手机号", c.phones, got.Phones)
			checkSet("姓名", c.names, got.Names)
		})
	}
}

// TestExtractContactSeparatesGroupAndQQ 验证群号与个人 QQ 不混淆。
//
// 两者都是 6~12 位纯数字，唯一区别是标签里有没有「群」字。
// 判错会让用户把活动群当成个人 QQ（或反之）。
func TestExtractContactSeparatesGroupAndQQ(t *testing.T) {
	// 同一条里既有个人 QQ 又有群号（真实样本 detail_4 的形态）
	desc := "负责人：蔡思雯 联系方式：17828028456 QQ：2042290424 活动交流群号：864719577"
	got := ExtractContact(desc)

	if len(got.GroupNos) != 1 || got.GroupNos[0] != "864719577" {
		t.Fatalf("群号应为 [864719577]，实际 %v", got.GroupNos)
	}
	if len(got.QQs) != 1 || got.QQs[0] != "2042290424" {
		t.Fatalf("个人QQ应为 [2042290424]，实际 %v", got.QQs)
	}
	// 群号不能出现在 QQ 列表里
	for _, q := range got.QQs {
		if q == "864719577" {
			t.Fatal("群号被误判成个人 QQ")
		}
	}
}

// TestExtractContactIgnoresEmailNumbers 验证邮箱里的数字不被当成 QQ。
//
// 真实样本：「发送至邮箱：1879296828@qq.com」
// 不先剔除 email 就会把 1879296828 当成 QQ 号。
func TestExtractContactIgnoresEmailNumbers(t *testing.T) {
	desc := "7.报名方式：各小班将运动员名单按通知文件格式发送至邮箱：1879296828@qq.com"
	got := ExtractContact(desc)

	for _, q := range got.QQs {
		if q == "1879296828" {
			t.Fatal("邮箱里的数字被误判成 QQ 号")
		}
	}
	for _, p := range got.Phones {
		if strings.Contains(p, "1879296828") {
			t.Fatal("邮箱里的数字被误判成手机号")
		}
	}
}

// TestExtractContactRejectsNonPersonNames 验证「综合办」这类词不被当成人名。
func TestExtractContactRejectsNonPersonNames(t *testing.T) {
	desc := "负责人及联系方式：综合办 张慧仪"
	got := ExtractContact(desc)

	for _, n := range got.Names {
		if n == "综合办" || n == "及联系方" || n == "联系方式" {
			t.Fatalf("非人名词被当成联系人：%q（全部=%v）", n, got.Names)
		}
	}
}

// TestExtractContactExtractsScoreText 验证赋分片段被提取。
func TestExtractContactExtractsScoreText(t *testing.T) {
	desc := "五、活动赋分：报名成功并按时提交作品，赋美育-文化艺术活动板块基础分0.5分；" +
		"文艺作品奖项设置一等奖1名、二等奖2名、三等奖3名，分别赋美育板块附加分1.5分、1分、0.5分。"
	got := ExtractContact(desc)

	if got.ScoreText == "" {
		t.Fatal("应提取到赋分片段")
	}
	if !strings.Contains(got.ScoreText, "分") {
		t.Fatalf("赋分片段应含「分」：%q", got.ScoreText)
	}
}

// TestExtractContactEmptyDesc 验证空正文安全返回。
func TestExtractContactEmptyDesc(t *testing.T) {
	for _, d := range []string{"", "   ", "\n\n"} {
		got := ExtractContact(d)
		if !got.Empty() {
			t.Fatalf("空正文应返回空结果，实际 %+v", got)
		}
	}
}

// ── 摘要去联系方式 ──────────────────────────────────────────

// TestSummaryWithoutContactRemovesPhones 验证摘要里没有手机号。
//
// summary 会出现在列表页（所有人可见），带手机号等于公开个人联系方式。
func TestSummaryWithoutContactRemovesPhones(t *testing.T) {
	desc := "理学院举办篮球赛，旨在加强各专业间的交流。活动负责人李同学:15640845905。"
	contact := ExtractContact(desc)
	summary := summaryWithoutContact(desc, contact)

	if strings.Contains(summary, "15640845905") {
		t.Fatalf("摘要不该含手机号：%q", summary)
	}
	if !strings.Contains(summary, "篮球赛") {
		t.Fatalf("摘要应保留正文内容：%q", summary)
	}
}

// TestSummaryWithoutContactRemovesGroups 验证摘要里没有群号。
func TestSummaryWithoutContactRemovesGroups(t *testing.T) {
	desc := "报名请加活动群：825703776，详情进群了解。"
	contact := ExtractContact(desc)
	summary := summaryWithoutContact(desc, contact)

	if strings.Contains(summary, "825703776") {
		t.Fatalf("摘要不该含群号：%q", summary)
	}
}

// TestSummaryLengthBounded 验证摘要长度受限。
func TestSummaryLengthBounded(t *testing.T) {
	desc := strings.Repeat("很长的活动描述内容。", 60)
	summary := summaryWithoutContact(desc, ContactInfo{})
	if len([]rune(summary)) > 120 {
		t.Fatalf("摘要应截断到 120 字，实际 %d", len([]rune(summary)))
	}
}

// ── 时间格式（两种接口）────────────────────────────────────

// TestParseActTimeBothFormats 验证两种真实格式都能解析。
func TestParseActTimeBothFormats(t *testing.T) {
	cases := []struct {
		raw    string
		wantOK bool
		desc   string
	}{
		// 老接口格式（带 .0）
		{"2018-04-19 23:30:00.0", true, "老接口 getActivityByName"},
		// 新接口格式（无 .0）
		{"2026-12-10 10:00:00", true, "新接口 getUserSchoolActList"},
		{"2026-12-18 12:00:00", true, "新接口 endTime"},
		// 非法
		{"2026-12-10T10:00:00", false, "T 分隔"},
		{"2026-12-10", false, "只有日期"},
		{"2026-12-10 10:00", false, "无秒"},
		{"", false, "空串"},
	}
	for _, c := range cases {
		_, ok := ParseActTime(c.raw)
		if ok != c.wantOK {
			t.Fatalf("%s：%q 期望 ok=%v，实际 %v", c.desc, c.raw, c.wantOK, ok)
		}
	}
}

// TestParseActTimeNewFormatCorrectness 验证新格式解析出的时刻正确。
func TestParseActTimeNewFormatCorrectness(t *testing.T) {
	got, ok := ParseActTime("2026-12-10 10:00:00")
	if !ok {
		t.Fatal("新格式应解析成功")
	}
	if got.Year() != 2026 || got.Month() != 12 || got.Day() != 10 || got.Hour() != 10 {
		t.Fatalf("解析时刻不对：%v", got)
	}
}
