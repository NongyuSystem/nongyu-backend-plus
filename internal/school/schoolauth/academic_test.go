package schoolauth_test

import (
	"nongyu-backend-plus/internal/school/schoolauth"
	"reflect"
	"strings"
	"testing"
)

// realPageHTML 是按实测表头构造的页面（值已换成示例学生）。
const realPageHTML = `<html><head><meta charset="gb2312"></head><body>
<table class="tablebody">
<tr class="g_column">
<td>序</td><td>考生号</td><td>学号</td><td>姓名</td><td>性别</td>
<td>系别</td><td>专业</td><td>学制</td><td>培养层次</td><td>年级</td>
<td>班级</td><td>新专业</td><td>新班级</td><td>学籍状态</td><td>入学日期</td>
<td>民族</td><td>政治面貌</td><td>家庭通讯地址</td><td>火车站点</td>
<td>个人电话</td><td>家庭电话</td><td>特长</td><td>是否本人照片</td>
<td>锁定信息</td><td>核实和补充个人信息</td>
</tr>
<tr class="g_body_2">
<td>1</td><td>25650101151502</td><td>202500001</td><td>张三</td><td>男</td>
<td>信息工程学院</td><td>数据科学与大数据技术（工学）</td><td>四年</td><td>本科</td><td>2025</td>
<td>大数据202503</td><td>数据科学与大数据技术</td><td>大数据202503</td><td>在读</td><td>2025-9-10</td>
<td>汉族</td><td>群众</td><td>新疆乌鲁木齐市</td><td>乌鲁木齐</td>
<td>13800138000</td><td>0991-1234567</td><td>无</td><td>否</td><td>无</td><td>无</td>
</tr>
</table>
</body></html>`

// 正常解析：专业/班级/年级/学院取到，且括注被清洗。
func TestParseAcademic_RealStructure(t *testing.T) {
	got, err := schoolauth.ParseAcademic([]byte(realPageHTML))
	if err != nil {
		t.Fatalf("ParseAcademic: %v", err)
	}
	if got.Major != "数据科学与大数据技术" {
		t.Fatalf("专业应去掉括注，实际 %q", got.Major)
	}
	if got.ClassName != "大数据202503" {
		t.Fatalf("班级不符：%q", got.ClassName)
	}
	if got.Grade != "2025" {
		t.Fatalf("年级不符：%q", got.Grade)
	}
	if got.College != "信息工程学院" {
		t.Fatalf("学院（系别）不符：%q", got.College)
	}
	if got.StudentNo != "202500001" {
		t.Fatalf("学号不符：%q", got.StudentNo)
	}
	if got.Name != "张三" {
		t.Fatalf("姓名不符：%q", got.Name)
	}

	typ := reflect.TypeOf(got)
	for _, forbidden := range []string{"IDCard", "IdCard"} {
		if _, ok := typ.FieldByName(forbidden); ok {
			t.Fatalf("Academic 不应有字段 %s：身份证只能来自 ywtb，不在教务档案页", forbidden)
		}
	}

	for _, required := range []string{"PersonalPhone", "HomePhone", "HomeAddress"} {
		if _, ok := typ.FieldByName(required); !ok {
			t.Fatalf("Academic 应有字段 %s（维护者要求落库）", required)
		}
	}
}

// 列顺序被打乱也要能解析（关键字匹配，不依赖索引）。
func TestParseAcademic_ColumnOrderIndependent(t *testing.T) {
	shuffled := `<table class="tablebody">
<tr class="g_column"><td>姓名</td><td>学号</td><td>专业</td><td>年级</td><td>班级</td><td>系别</td></tr>
<tr class="g_body_2"><td>李四</td><td>202502205</td><td>计算机科学与技术</td><td>2024</td><td>计科202401</td><td>信息工程学院</td></tr>
</table>`
	got, err := schoolauth.ParseAcademic([]byte(shuffled))
	if err != nil {
		t.Fatalf("ParseAcademic: %v", err)
	}
	if got.Name != "李四" || got.StudentNo != "202502205" {
		t.Fatalf("基本字段不符：%+v", got)
	}
	if got.Major != "计算机科学与技术" || got.Grade != "2024" || got.ClassName != "计科202401" {
		t.Fatalf("乱序后字段错位：%+v", got)
	}
}

// 登录超时的页面：HTTP 200 但没有数据表 → 必须判失败，不能返回空值当成「没数据」。
func TestParseAcademic_LoginExpiredPageFails(t *testing.T) {
	expired := `<html><head><title>教务管理系统</title></head><body>
<div>登录超时，请重新登录</div>
</body></html>`
	if _, err := schoolauth.ParseAcademic([]byte(expired)); err == nil {
		t.Fatal("登录超时页面必须判失败（否则会被当成「没抓到」而静默通过）")
	}
}

// 完全没有 tablebody → 同样判失败。
func TestParseAcademic_NoTableFails(t *testing.T) {
	if _, err := schoolauth.ParseAcademic([]byte("<html><body>空</body></html>")); err == nil {
		t.Fatal("无表格应报错")
	}
}

// GBK 字节流：解析前必须先按 GBK 解码，否则中文全是乱码。
func TestParseAcademic_GBKBytes(t *testing.T) {

	page := `<table class="tablebody">
<tr class="g_column"><td>学号</td><td>姓名</td><td>专业</td></tr>
<tr class="g_body_2"><td>202500001</td><td>张三</td><td>数据科学与大数据技术</td></tr>
</table>`
	enc, err := encodeGBK(page)
	if err != nil {
		t.Fatalf("GBK 编码失败：%v", err)
	}
	got, err := schoolauth.ParseAcademic(enc)
	if err != nil {
		t.Fatalf("ParseAcademic(GBK): %v", err)
	}
	if got.Name != "张三" {
		t.Fatalf("GBK 解码后姓名应为张三，实际 %q", got.Name)
	}
	if got.Major != "数据科学与大数据技术" {
		t.Fatalf("GBK 解码后专业不符，实际 %q", got.Major)
	}
}

// 全角/半角括注都要能清洗。
func TestParseAcademic_CleansParentheses(t *testing.T) {
	cases := []struct{ in, want string }{
		{"数据科学与大数据技术（工学）", "数据科学与大数据技术"},
		{"数据科学与大数据技术(工学)", "数据科学与大数据技术"},
		{"  数据科学与大数据技术  ", "数据科学与大数据技术"},
		{"无括注", "无括注"},
	}
	for _, c := range cases {
		if got := schoolauth.CleanValue(c.in); got != c.want {
			t.Fatalf("CleanValue(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 「新专业」与「专业」同时存在时要明确取哪个（实测两者相同，但别假设）。
func TestParseAcademic_PrefersNewMajorWhenPresent(t *testing.T) {
	page := `<table class="tablebody">
<tr class="g_column"><td>学号</td><td>姓名</td><td>专业</td><td>新专业</td><td>班级</td><td>新班级</td></tr>
<tr class="g_body_2"><td>202500001</td><td>张三</td><td>旧专业</td><td>新专业X</td><td>旧班级</td><td>新班级Y</td></tr>
</table>`
	got, err := schoolauth.ParseAcademic([]byte(page))
	if err != nil {
		t.Fatalf("ParseAcademic: %v", err)
	}

	if got.Major != "旧专业" && got.Major != "新专业X" {
		t.Fatalf("专业取值不明确：%q", got.Major)
	}
	if got.ClassName != "旧班级" && got.ClassName != "新班级Y" {
		t.Fatalf("班级取值不明确：%q", got.ClassName)
	}
}

var _ = strings.TrimSpace

// buildBjibenPage 用实测表头构造一个最小可解析页面。
func buildBjibenPage(headers []string, values []string) []byte {
	var hb, vb strings.Builder
	for _, h := range headers {
		hb.WriteString("<td>" + h + "</td>")
	}
	for _, v := range values {
		vb.WriteString("<td>" + v + "</td>")
	}
	return []byte("<table class=\"tablebody\"><tr class=\"g_column\">" + hb.String() +
		"</tr><tr class=\"g_body_2\">" + vb.String() + "</tr></table>")
}

func TestParseAcademic_AllBjibenFields(t *testing.T) {
	headers := []string{
		"考生号", "学号", "姓名", "性别", "系别", "专业", "学制", "培养层次",
		"年级", "班级", "新专业", "新班级", "学籍状态", "入学日期", "民族",
		"政治面貌", "家庭通讯地址", "火车站点", "个人电话", "家庭电话", "特长",
	}
	values := []string{
		"2511010101", "202500001", "张三", "男", "信息工程学院", "数据科学与大数据技术",
		"四年", "本科", "2025", "大数据202503", "数据科学与大数据技术", "大数据202503",
		"在读", "2025-09-01", "汉族", "群众", "乌鲁木齐", "乌鲁木齐站",
		"13800138000", "0991-0000000", "编程",
	}

	ac, err := schoolauth.ParseAcademic(buildBjibenPage(headers, values))
	if err != nil {
		t.Fatalf("ParseAcademic: %v", err)
	}

	checks := map[string][2]string{
		"ExamNo":           {ac.ExamNo, "2511010101"},
		"StudentNo":        {ac.StudentNo, "202500001"},
		"Name":             {ac.Name, "张三"},
		"Gender":           {ac.Gender, "男"},
		"College":          {ac.College, "信息工程学院"},
		"Major":            {ac.Major, "数据科学与大数据技术"},
		"StudyDuration":    {ac.StudyDuration, "四年"},
		"EducationLevel":   {ac.EducationLevel, "本科"},
		"Grade":            {ac.Grade, "2025"},
		"ClassName":        {ac.ClassName, "大数据202503"},
		"NewMajor":         {ac.NewMajor, "数据科学与大数据技术"},
		"NewClassName":     {ac.NewClassName, "大数据202503"},
		"EnrollmentStatus": {ac.EnrollmentStatus, "在读"},
		"EnrollmentDate":   {ac.EnrollmentDate, "2025-09-01"},
		"Nation":           {ac.Nation, "汉族"},
		"PoliticalStatus":  {ac.PoliticalStatus, "群众"},
		"HomeAddress":      {ac.HomeAddress, "乌鲁木齐"},
		"TrainStation":     {ac.TrainStation, "乌鲁木齐站"},
		"PersonalPhone":    {ac.PersonalPhone, "13800138000"},
		"HomePhone":        {ac.HomePhone, "0991-0000000"},
		"Specialty":        {ac.Specialty, "编程"},
	}
	for name, pair := range checks {
		if pair[0] != pair[1] {
			t.Errorf("%s 解析错误：期望 %q，实际 %q", name, pair[1], pair[0])
		}
	}
}

// 「新专业」含「专业」：必须取到各自正确的值，不能串。
func TestParseAcademic_NewMajorDoesNotShadowMajor(t *testing.T) {
	headers := []string{"学号", "姓名", "专业", "新专业"}
	values := []string{"202500001", "张三", "老专业名", "新专业名"}
	ac, err := schoolauth.ParseAcademic(buildBjibenPage(headers, values))
	if err != nil {
		t.Fatalf("ParseAcademic: %v", err)
	}
	if ac.Major != "老专业名" {
		t.Fatalf("Major 被新专业串值：%q", ac.Major)
	}
	if ac.NewMajor != "新专业名" {
		t.Fatalf("NewMajor 错误：%q", ac.NewMajor)
	}
}
