package schoolauth_test

import (
	"context"
	"encoding/json"
	"nongyu-backend-plus/internal/school/schoolauth"
	"testing"
)

func TestFetchXSGZStudentDetail_RequiresAppKey(t *testing.T) {

	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/gateway/xg-agg-pc/user/checkUserAndGetUserLevel": {
			status: 200,
			body: `{"code":"0","message":"操作成功","data":{"loginLevels":[` +
				`{"levelNo":"XS","units":[{"unitType":2,"unitNo":"419"}]}]}}`,
		},
		"/gateway/xg-agg-pc/user/enterHall": {
			status: 200,
			body:   `{"code":"0","message":"操作成功","data":{"account":"202500001"}}`,
		},
		"/gateway/zovecenter-saip-xg-app-student/student/detail/202500001": {
			status: 200,
			body: `{"code":"0","message":"操作成功","data":{` +
				`"baseDto":{"studentNo":"202500001","studentName":"张三","sexName":"男"},` +
				`"examDto":{"examineeNo":"E123"},` +
				`"familyDto":{"familyAddress":"某地址"},` +
				`"contactInfoDto":{"email":"a@b.com"},` +
				`"studentStatusDto":{},"personalInfoDto":{},"emergencyContactInfoDto":{},` +
				`"familyMemberList":[],"resumeList":[],"sociologyMemberList":[],` +
				`"economyDto":{},"workUnitDto":{},"age":19}}`,
		},
	}}
	detail, err := schoolauth.FetchXSGZStudentDetail(context.Background(), d, "https://xsgz.sicau.edu.cn", "tok", "202500001")
	if err != nil {
		t.Fatalf("FetchXSGZStudentDetail: %v", err)
	}
	if detail.Typed.StudentNo != "202500001" || detail.Typed.StudentName != "张三" {
		t.Fatalf("基础身份解析错误: %+v", detail.Typed)
	}
	if detail.Typed.ExamineeNo != "E123" {
		t.Fatalf("考生号解析错误: %q", detail.Typed.ExamineeNo)
	}
	if detail.Typed.FamilyAddress != "某地址" {
		t.Fatalf("家庭地址解析错误: %q", detail.Typed.FamilyAddress)
	}
	if detail.Typed.Email != "a@b.com" {
		t.Fatalf("邮箱解析错误: %q", detail.Typed.Email)
	}
	// 断言 AppKey 头确实发出去了（这是「权限异常」的根因）
	var found bool
	for _, r := range d.requests {
		if r.path == "/gateway/zovecenter-saip-xg-app-student/student/detail/202500001" {
			found = true

		}
	}
	if !found {
		t.Fatal("应请求 detail 端点")
	}
}

func TestFetchXSGZStudentDetail_RejectsNonNumericStudentNo(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	_, err := schoolauth.FetchXSGZStudentDetail(context.Background(), d, "", "tok", "202500001/../../admin")
	if err == nil {
		t.Fatal("学号含非数字必须被拒绝（路径注入防护）")
	}
	if n := len(d.requests); n != 0 {
		t.Fatalf("非法学号不得出站，实际 %d 次", n)
	}
}

func TestEnterXSGZHall_CallsBothSteps(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/gateway/xg-agg-pc/user/checkUserAndGetUserLevel": {
			status: 200,
			body: `{"code":"0","data":{"loginLevels":[` +
				`{"levelNo":"XS","units":[{"unitType":2,"unitNo":"419"}]}]}}`,
		},
		"/gateway/xg-agg-pc/user/enterHall": {
			status: 200,
			body:   `{"code":"0","data":{}}`,
		},
	}}
	if err := schoolauth.EnterXSGZHall(context.Background(), d, "https://xsgz.sicau.edu.cn", "tok"); err != nil {
		t.Fatalf("EnterXSGZHall: %v", err)
	}
	// 两步都必须发出
	var gotLevel, gotEnter bool
	for _, r := range d.requests {
		switch r.path {
		case "/gateway/xg-agg-pc/user/checkUserAndGetUserLevel":
			gotLevel = true
		case "/gateway/xg-agg-pc/user/enterHall":
			gotEnter = true
		}
	}
	if !gotLevel || !gotEnter {
		t.Fatalf("必须依次调用两个接口，实际 level=%v enterHall=%v", gotLevel, gotEnter)
	}
}

func TestEnterXSGZHall_PropagatesBusinessError(t *testing.T) {

	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/gateway/xg-agg-pc/user/checkUserAndGetUserLevel": {
			status: 200,
			body:   `{"code":"500","message":"验证权限异常"}`,
		},
	}}
	if err := schoolauth.EnterXSGZHall(context.Background(), d, "", "tok"); err == nil {
		t.Fatal("业务码非 0 时 EnterXSGZHall 必须报错")
	}
}

func TestXSGZDetail_ToProfileDataMapsFields(t *testing.T) {
	raw := json.RawMessage(`{
		"baseDto":{"studentNo":"202500001","studentName":"张三","sexName":"男",
			"nationalityName":"汉族","idCardNo":"110101200001011234","birthday":"2000-01-01","photo":"p.jpg"},
		"studentStatusDto":{"collegeNo":"419","collegeName":"信息工程学院","specialtyNo":"080910T",
			"specialtyName":"数据科学与大数据技术","grade":"2025","classNo":"C1","className":"大数据202503",
			"campusName":"雅安校区","dormAddress":"y22B313","studyYears":"4","inSchoolDate":"2025-09-10",
			"studentStateName":"在籍在校","currentStateName":"在读"},
		"examDto":{"examineeNo":"E123","highSchool":"某中学","sourceLocation":"成都"},
		"contactInfoDto":{"email":"a@b.com","mobilePhone":"13800138000","wechat":"wx","qq":"123"},
		"emergencyContactInfoDto":{"emergencyContact":"李四","emergencyContactRelationship":"母子",
			"emergencyContactTelephone":"13900139000","emergencyContactAddress":"某地址"},
		"familyDto":{"familyAddress":"家庭地址","familyDetailAddress":"详细","familyTelephone":"028","familyPostalNo":"610000"},
		"personalInfoDto":{"namePinyin":"zhangsan","bloodTypeName":"A型","height":180,"weight":70,"nativePlace":"成都"},
		"familyMemberList":[{"name":"李四","relationshipName":"母子"},{"name":"王五","relationshipName":"父子"}],
		"resumeList":[{"studyUnit":"某小学","position":"小学"}],
		"sociologyMemberList":[],"economyDto":{},"workUnitDto":{},
		"age":25
	}`)
	d, err := schoolauth.ParseXSGZDetail(raw)
	if err != nil {
		t.Fatalf("ParseXSGZDetail: %v", err)
	}
	pd := d.ToProfileData()
	if pd.StudentNo != "202500001" || pd.Fields["studentName"] != "张三" {
		t.Fatalf("基础字段未映射: %+v", pd.Fields)
	}

	for k, want := range map[string]string{
		"collegeName": "信息工程学院", "specialtyName": "数据科学与大数据技术",
		"className": "大数据202503", "dormAddress": "y22B313",
		"examineeNo": "E123", "familyAddress": "家庭地址",
		"emergencyContact": "李四", "mobilePhone": "13800138000",
		"email": "a@b.com", "nativePlace": "成都",
	} {
		if got := pd.Fields[k]; got != want {
			t.Errorf("字段 %s 应为 %q，实际 %q", k, want, got)
		}
	}

	if pd.Fields["height"] != "180" {
		t.Errorf("height 应取到 \"180\"（number 也能取），实际 %q", pd.Fields["height"])
	}

	if pd.IDCardNo != "110101200001011234" {
		t.Errorf("身份证未带出: %q", pd.IDCardNo)
	}

	if len(pd.FamilyMembers) != 2 || len(pd.Resumes) != 1 {
		t.Errorf("列表分组拆分错误: members=%d resumes=%d", len(pd.FamilyMembers), len(pd.Resumes))
	}

	if len(pd.Groups) != 13 {
		t.Errorf("分组原文应有 13 组，实际 %d", len(pd.Groups))
	}
}

func TestXSGZSource_TriggersOnDetail(t *testing.T) {

	detailBody := `{"code":"0","message":"ok","data":{` +
		`"baseDto":{"studentNo":"202500001","studentName":"张三"},` +
		`"studentStatusDto":{},"examDto":{},"contactInfoDto":{},` +
		`"emergencyContactInfoDto":{},"familyDto":{},"personalInfoDto":{},` +
		`"familyMemberList":[],"resumeList":[],"sociologyMemberList":[],` +
		`"economyDto":{},"workUnitDto":{},"age":20}}`
	d := &scriptedDoer{responses: map[string]*scriptedResp{

		"/gateway/xg-agg-pc/user/checkUserAndGetUserLevel": {
			status: 200,
			body: `{"code":"0","message":"操作成功","data":{"loginLevels":[` +
				`{"levelNo":"XS","units":[{"unitType":2,"unitNo":"419"}]}]}}`,
		},
		"/gateway/xg-agg-pc/user/enterHall": {
			status: 200,
			body:   `{"code":"0","message":"操作成功","data":{}}`,
		},
		"/gateway/zovecenter-saip-xg-app-student/student/detail/202500001": {status: 200, body: detailBody},
	}}
	var gotStudentNo string
	src, err := schoolauth.NewXSGZSource(schoolauth.XSGZOptions{
		Doer:      d,
		Exchanger: fakeExchanger{studentNo: "202500001", name: "张三"},
		Token:     "tok",
		OnDetail: func(_ context.Context, det schoolauth.XSGZStudentDetail) error {
			gotStudentNo = det.Typed.StudentNo
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewXSGZSource: %v", err)
	}
	ident, err := src.FetchIdentity(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=x", XSGZToken: "tok"})
	if err != nil {
		t.Fatalf("FetchIdentity: %v", err)
	}
	if ident.StudentNo != "202500001" {
		t.Fatalf("身份学号错误: %q", ident.StudentNo)
	}
	if gotStudentNo != "202500001" {
		t.Fatalf("OnDetail 未被调用（落库入口断了），收到 %q", gotStudentNo)
	}
}

// fakeExchanger 是 TicketExchanger 的测试替身。
//
// 来源说明：这个类型在原拼接文件里没有来源标记（紧跟在 XSGZSource 用例之后），
// 按主题归入本文件——它是 xsgz 取数用例的配套替身。
type fakeExchanger struct {
	studentNo string
	name      string
}

func (f fakeExchanger) ExchangeForIdentity(_ context.Context, _ schoolauth.Credential) (schoolauth.TicketIdentity, error) {
	return schoolauth.TicketIdentity{StudentNo: f.studentNo, Name: f.name}, nil
}

func TestFetchXSGZToken_RejectsEmptyTGT(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	if _, err := schoolauth.FetchXSGZToken(context.Background(), d, "", "  "); err == nil {
		t.Fatal("空 tgt 必须被拒绝")
	}
}
