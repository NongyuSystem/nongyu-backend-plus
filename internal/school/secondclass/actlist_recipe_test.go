package secondclass

// actList 配方归属的守卫测试。
//
// ## 为什么要这份测试
//
// 2026-12-10 实测发现两个问题，都靠这份测试防止回退：
//
// 1. **主配方曾指向老接口 getActivityByName**，而老接口的 title 必填
//    （空串 code:11）、数据止于 2024-10。客户端拿到那条配方就永远看不到
//    2025/2026 的活动，而且还不明白为什么「不输关键字就报错」。
//
// 2. **schema 的 id 只允许 integer**，而老接口返回的是 string
//    （"100000532"）。两处若不同步，客户端回传的 payload 会被 schema
//    拒绝（invalid_payload），整条缓存链路静默失效。
//
// 这两件事都不会在编译期报错，只会在线上以「缓存永远是空」的形式出现，
// 所以必须用测试钉住。

import (
	"strings"
	"testing"
)

// TestActListRecipePointsToNewEndpoint 是**最关键的一条**：
// actList 的主配方必须指向新接口 getUserSchoolActList。
//
// 老接口的三个硬伤（实测）：
//   - title 必填，空串返回 code:11
//   - 按相关度排序，数据止于 2024-10（翻到第 363 页才见 2024-10-19）
//   - 无 sortType，无法按开始/结束时间排序
//
// 新接口同时支持「列全部」（actName 留空返回最新 20 条）与
// 「按名称搜」（actName=篮球 返回 6 条名称匹配的 2026 年活动）。
func TestActListRecipePointsToNewEndpoint(t *testing.T) {
	r, ok := RecipeFor(DataTypeActList)
	if !ok {
		t.Fatal("actList 应有一条主配方")
	}

	if !strings.Contains(r.Path, "getUserSchoolActList") {
		t.Fatalf("actList 主配方应指向 getUserSchoolActList，实际 %q\n"+
			"老接口 getActivityByName 的 title 必填且数据止于 2024，"+
			"不能作为列表主配方", r.Path)
	}
	if strings.Contains(r.Path, "solrAct") {
		t.Fatalf("actList 主配方不该用 solrAct 老接口，实际 %q", r.Path)
	}
}

// TestActListRecipeHasNoRequiredParams 验证主配方**没有必填参数**。
//
// 新接口实测：三个参数（actName / page / sortType）全不传也能正常返回
// code:0 + 20 条最新活动。主配方若标了 Required，客户端会强迫用户
// 先填点什么，就又回到老接口那个坑里。
func TestActListRecipeHasNoRequiredParams(t *testing.T) {
	r, ok := RecipeFor(DataTypeActList)
	if !ok {
		t.Fatal("actList 应有一条主配方")
	}
	for _, p := range r.Params {
		if p.Required {
			t.Fatalf("主配方不该有必填参数（实测留空可列全部），"+
				"但 %q 标了 Required", p.Name)
		}
	}
}

// TestActListRecipeDeclaresSearchParam 验证按名称搜的能力已声明。
//
// 实测 actName=篮球 → 6 条、actName=不存在词 → 0 条，
// 说明「按名称搜」就是这一个参数，客户端不需要另一条配方。
func TestActListRecipeDeclaresSearchParam(t *testing.T) {
	r, ok := RecipeFor(DataTypeActList)
	if !ok {
		t.Fatal("actList 应有一条主配方")
	}
	found := false
	for _, p := range r.Params {
		if p.Name == "actName" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("主配方应声明 actName 参数以支持按名称搜")
	}
}

// TestLegacyActivityByNameRecipeRetained 验证老配方**保留且可取**。
//
// 维护者定案「两个配方都存在就留着」。所以老配方必须还能通过
// RecipeForID 取到，但**不能**是 actList 的主配方。
func TestLegacyActivityByNameRecipeRetained(t *testing.T) {
	r, ok := RecipeForID("secondclass.act.getActivityByName")
	if !ok {
		t.Fatal("老配方应保留并可经 RecipeForID 取到（维护者定案两个都留）")
	}
	if r.Path != "/query/solrAct/v1.0.0/getActivityByName" {
		t.Fatalf("老配方路径不对: %q", r.Path)
	}
	if r.URL != BaseURL+r.Path {
		t.Fatalf("URL 应由 Path 生成，实际 %q", r.URL)
	}

	// 老接口的 title 必填，配方必须如实标出，
	// 否则客户端会以为可以不传而踩 code:11。
	var titleParam *RecipeParam
	for i := range r.Params {
		if r.Params[i].Name == "title" {
			titleParam = &r.Params[i]
			break
		}
	}
	if titleParam == nil {
		t.Fatal("老配方应声明 title 参数")
	}
	if !titleParam.Required {
		t.Fatal("老接口的 title 必填（空串 code:11），配方的 Required 必须为 true")
	}
}

// TestLegacyRecipeNotInWriteRecipes 验证老配方**没有**混进写配方表。
//
// writeRecipes 被 TestWriteRecipes_ExactlyFourteenUniqueIDs 守着
// 「恰好 14 条写操作」。把读配方塞进去会破坏那张表的语义。
func TestLegacyRecipeNotInWriteRecipes(t *testing.T) {
	if _, ok := writeRecipes["secondclass.act.getActivityByName"]; ok {
		t.Fatal("老读配方不该混进 writeRecipes（那张表只放 14 条写操作）")
	}
	if _, ok := legacyReadRecipes["secondclass.act.getActivityByName"]; !ok {
		t.Fatal("老读配方应在 legacyReadRecipes 表里")
	}
}

// TestActListSchemaAcceptsBothIDTypes 验证 schema 接受 id 的两种类型。
//
// 两个接口的 id 类型不一致（实测）：
//   - 老 getActivityByName：string "100000532"
//   - 新 getUserSchoolActList：integer 100388982
//
// 若 schema 只允许 integer，客户端用老配方取到 string 后回传会被
// 校验拒绝（invalid_payload），缓存链路静默失效。
func TestActListSchemaAcceptsBothIDTypes(t *testing.T) {
	v, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("schema 校验器应能启动: %v", err)
	}

	cases := []struct {
		name string
		id   string
	}{
		{"新接口的整数 id", `100388982`},
		{"老接口的字符串 id", `"100000532"`},
		{"null", `null`},
	}

	for _, c := range cases {
		body := `{"schemaVersion":1,"payload":[{"id":` + c.id + `,"title":"测试活动"}]}`
		if err := v.Validate(DataTypeActList, []byte(body)); err != nil {
			t.Fatalf("%s 应通过 actList 校验，实际被拒: %v", c.name, err)
		}
	}
}

// TestActListSchemaHasScopeFields 验证 schema 覆盖新接口的范围字段。
//
// 这两个字段用于个性化推荐，缺了会让客户端回传时被拒绝，
// 或者让「活动范围」这条信息在缓存里丢失。
func TestActListSchemaHasScopeFields(t *testing.T) {
	v, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("schema 校验器应能启动: %v", err)
	}

	body := `{"schemaVersion":1,"payload":[{
		"id":100388982,
		"title":"测试",
		"allowCollegeNames":["园艺学院"],
		"allowClassNames":["2026","2025"],
		"realPeriod":0.5
	}]}`
	if err := v.Validate(DataTypeActList, []byte(body)); err != nil {
		t.Fatalf("含范围字段的 payload 应通过校验，实际: %v", err)
	}
}

// TestActDetailSchemaAcceptsBothIDTypes 验证 actDetail 同样容忍 id 两类型。
func TestActDetailSchemaAcceptsBothIDTypes(t *testing.T) {
	v, err := NewSchemaValidator()
	if err != nil {
		t.Fatalf("schema 校验器应能启动: %v", err)
	}
	for _, id := range []string{`100388982`, `"100000532"`, `null`} {
		body := `{"schemaVersion":1,"payload":{"id":` + id + `,"title":"测试"}}`
		if err := v.Validate(DataTypeActDetail, []byte(body)); err != nil {
			t.Fatalf("id=%s 应通过 actDetail 校验，实际: %v", id, err)
		}
	}
}
