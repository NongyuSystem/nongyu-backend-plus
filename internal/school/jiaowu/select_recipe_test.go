package jiaowu

import (
	"strings"
	"testing"
)

// TestSelectRecipes_DirectAndVPN 锁死选课/退课相关配方：
// 直连形态给 jiaowu 直连地址，WebVPN 形态给网关编码地址（同 path 明文保留）。
func TestSelectRecipes_DirectAndVPN(t *testing.T) {
	directCases := map[DataType]string{
		DataTypeKaikeYuxuan:     "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/kaike_yuxuan.asp?title_id1=1",
		DataTypeKaikeCategories: "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/kai.asp?title_id1=2",
		DataTypeXuanKeShow:      "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuankeshow.asp?title_id1=3",
		DataTypeShenQingList:    "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/shenqinglist.asp?title_id1=8",
		DataTypeXuanYuxuanClear: "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuan_yuxuan_d.asp",
		DataTypeXueqiList:       "https://jiaowu.sicau.edu.cn/jiaoshi/bangong/main/xqzt.asp",
	}
	for dt, want := range directCases {
		if got := recipeOf(dt, AccessDirect); got.Address != want {
			t.Errorf("%s direct address = %q, want %q", dt, got.Address, want)
		}
		v := recipeOf(dt, AccessVPN)
		if !strings.Contains(v.Address, "https://webvpn.sicau.edu.cn/https/") {
			t.Errorf("%s vpn address 应为网关编码地址，实际 %q", dt, v.Address)
		}
		if !strings.Contains(v.Address, want[len("https://jiaowu.sicau.edu.cn"):]) {
			t.Errorf("%s vpn address 应保留明文 path/query，实际 %q", dt, v.Address)
		}
		if v.Parser == "" {
			t.Errorf("%s 缺少 parser", dt)
		}
	}

	// 需要客户端拼参数的写/列表配方：Address 为空，BasePath + Needs 必须有。
	baseCases := map[DataType]string{
		DataTypeKaikeSelect:    "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/kaike.asp?title_id1=2",
		DataTypeXuanKe:         "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuan_2018.asp",
		DataTypeTuiKe:          "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/ce.asp",
		DataTypeXueqiSwitch:    "https://jiaowu.sicau.edu.cn/jiaoshi/bangong/main/xqzt.asp?dizhi=&title_id1=0",
		DataTypeXuanYuxuan:     "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuan_yuxuan.asp?title_id1=1",
		DataTypeXuanYuxuanSave: "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuan_yuxuan_save.asp",
		DataTypeTuiJiaoCai:     "https://jiaowu.sicau.edu.cn/xuesheng/gongxuan/gongxuan/xuankeshow.asp?title_id1=3",
	}
	for dt, want := range baseCases {
		got := recipeOf(dt, AccessDirect)
		if got.Address != "" {
			t.Errorf("%s 应只给 BasePath，实际 Address=%q", dt, got.Address)
		}
		if got.BasePath != want {
			t.Errorf("%s BasePath = %q, want %q", dt, got.BasePath, want)
		}
		if got.Needs == "" {
			t.Errorf("%s 必须说明缺什么参数（Needs 为空）", dt)
		}
		v := recipeOf(dt, AccessVPN)
		if !strings.Contains(v.BasePath, "https://webvpn.sicau.edu.cn/https/") {
			t.Errorf("%s vpn BasePath 应为网关编码地址，实际 %q", dt, v.BasePath)
		}
	}
}

// TestValidate_XuanKeShow_TextbookOrderId 锁定 xuankeshow 的教材订购 id 字段：
// 取自每行 <form name="jcup"> 里的 hidden input[name=id]（两次抓取实测稳定，可缓存），
// 数字串才合法，非数字应被 schema 拒。
func TestValidate_XuanKeShow_TextbookOrderId(t *testing.T) {
	v, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("NewSchemaValidator 失败: %v", err)
	}
	good := []byte(`{"schemaVersion":1,"payload":[
		{"index":"1","courseName":"MATLAB程序设计","buyTextbook":"否","textbookOrderId":"50889166"}]}`)
	if err := v.Validate(DataTypeXuanKeShow, good); err != nil {
		t.Errorf("带数字教材订购 id 的 xuankeshow 载荷被拒: %v", err)
	}
	bad := []byte(`{"schemaVersion":1,"payload":[
		{"index":"1","courseName":"MATLAB程序设计","textbookOrderId":"abc"}]}`)
	if err := v.Validate(DataTypeXuanKeShow, bad); err == nil {
		t.Error("非数字 textbookOrderId 应被拒")
	}
}
