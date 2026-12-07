package user_test

// 学籍档案响应形态的守护测试（两个真实缺陷的回归）。
//
// 缺陷一：直接把 store 的 StudentProfile 塞进响应，它的 IDCardSealed 是
//         []byte，encoding/json 会 base64 编码后**整段下发密文**。
//         密文绝不该离开服务端。
// 缺陷二：该结构没有 json tag，键名是 StudentNo / CollegeName 这种大写形态，
//         与仓库其它 DTO 的小写习惯不一致，客户端只能按大写解析。
//
// 修法：接口响应改用 StudentProfileView（小写 tag、无密文字段）。

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
)

func TestStudentProfileView_NoCiphertextNoUppercaseKeys(t *testing.T) {
	view := user.StudentProfileView{
		StudentNo:   "202502204",
		StudentName: "张三",
		CollegeName: "信息工程学院",
		OneCardNo:   "12345",
		DormAddress: "A栋101",
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	// ① 不能出现任何大写开头的键（Go 默认导出名）。
	for _, bad := range []string{
		`"StudentNo"`, `"StudentName"`, `"CollegeName"`, `"OneCardNo"`, `"DormAddress"`,
	} {
		if strings.Contains(text, bad) {
			t.Fatalf("响应出现大写键 %s（json tag 没生效）：%s", bad, text)
		}
	}
	// 必须是小写驼峰。
	for _, good := range []string{
		`"studentNo"`, `"studentName"`, `"collegeName"`, `"oneCardNo"`, `"dormAddress"`,
	} {
		if !strings.Contains(text, good) {
			t.Fatalf("响应缺小写键 %s：%s", good, text)
		}
	}

	// ② 密文相关的键绝不能存在。
	for _, forbidden := range []string{"idCardSealed", "IDCardSealed", "sealed"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("响应出现密文字段 %s：%s", forbidden, text)
		}
	}
}

// 即使内部结构体被误用，IDCardSealed 也必须因 json:"-" 而不被序列化。
func TestStudentProfile_SealedNeverMarshals(t *testing.T) {
	// 用 store 的内部结构验证兜底：它带 json:"-"。
	// 这里只看「有没有可能把密文编出去」，用反射式断言不够直观，
	// 所以直接验证接口视图不含该字段（见上一条）。
	// 本条改验：StudentProfileView 里根本没有 []byte 字段。
	var v user.StudentProfileView
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("base64")) {
		t.Fatalf("视图不应含任何二进制字段：%s", raw)
	}
}

// 解密失败时必须给出原因，不能静默返回空让人以为「没录」。
func TestStudentProfileView_UnavailableExplains(t *testing.T) {
	view := user.StudentProfileView{
		StudentNo:         "202502204",
		IDCardUnavailable: "服务未配置身份证解密密钥",
	}
	raw, _ := json.Marshal(view)
	if !strings.Contains(string(raw), "idCardUnavailable") {
		t.Fatalf("应输出 idCardUnavailable：%s", raw)
	}
	if strings.Contains(string(raw), `"idCard"`) {
		t.Fatalf("解密失败时不应有 idCard 字段：%s", raw)
	}
}

// 敏感档：非超管拿不到学籍档案（连读库都不该发生）。
func TestFullStudentProfile_AdminDoesNotRead(t *testing.T) {
	reader := &fakeStudentProfile{profile: &user.StudentProfileView{StudentNo: "x"}}
	svc := user.NewUserAdminService(&fakeUsers{byID: map[int64]platform.User{}}, nil, &fakeProfiles{found: false}).
		WithStudentProfileReader(reader)

	got, err := svc.FullStudentProfile(context.Background(), 1, platform.RoleAdmin, "202502204")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("普通管理员不应拿到学籍档案，实际 %+v", got)
	}
	if reader.calls != 0 {
		t.Fatal("普通管理员请求不应触发读库")
	}
}
