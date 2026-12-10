package feed

// 隐私边界测试：按「数据来源」划界。
//
// 规则（2026-12-10 维护者定，详见 privacy.go）：
//   - 农屿平台内用户隐私不能泄露；
//   - i川农（icn）的数据可以正常使用，含联系人姓名/手机/QQ/群号。
//
// 这组测试的意义：这条边界**按来源划分，不按字段名划分**。
// 同样的 `phones` 字段，来自 icn 可用、来自农屿档案不可用。
// 没有测试守着，后来人很容易「看到手机号就删」，把 icn 的正常数据误杀；
// 或者反过来「反正都是活动数据」把农屿用户档案也透出去。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// contextBackg 是测试用的背景 context。
func contextBackg() context.Context { return context.Background() }

// TestIcnContactDataIsKept 验证 icn 的联系人数据**保留**在 payload 里。
//
// 这是「不要误删」的那一半：有人看到 phones 就以为要脱敏，
// 但那是二课平台公布的活动负责人联系方式。
func TestIcnContactDataIsKept(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := contextBackg()

	// 真实形状：描述里含负责人姓名与手机号
	a := realActivity()
	a.Description = "活动负责人李同学:15640845905。报名联系 17738288075。QQ 群 575125640。"

	res, err := svc.SubmitActivities(ctx, 570, "test", []ActivityInput{a})
	if err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	if res.Accepted != 1 {
		t.Fatalf("应接受 1 条，实际 accepted=%d skipped=%d", res.Accepted, res.Skipped)
	}

	it, err := repo.FindByID(ctx, 1)
	if err != nil {
		t.Fatalf("取回失败：%v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(it.Payload, &payload); err != nil {
		t.Fatalf("payload 不是合法 JSON：%v", err)
	}

	// icn 的联系方式**应当保留**
	if _, ok := payload["phones"]; !ok {
		t.Fatal("icn 的手机号应保留在 payload 里（按隐私规则不算农屿用户隐私）")
	}
	phones, _ := payload["phones"].([]any)
	if len(phones) == 0 {
		t.Fatal("应提取到手机号")
	}
	if _, ok := payload["contactNames"]; !ok {
		t.Fatal("icn 的联系人姓名应保留")
	}
}

// TestSummaryStillHidesContacts 验证摘要**仍要去掉**联系方式。
//
// 保留 ≠ 到处展示：payload 给详情页用，摘要给列表页用。
// 列表页扫一眼就能看到一堆手机号是没必要的。
func TestSummaryStillHidesContacts(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := contextBackg()

	a := realActivity()
	a.Description = "活动负责人李同学:15640845905，欢迎参加。"

	if _, err := svc.SubmitActivities(ctx, 570, "test", []ActivityInput{a}); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	it, _ := repo.FindByID(ctx, 1)

	if strings.Contains(it.Summary, "15640845905") {
		t.Fatalf("摘要里不该出现手机号：%q", it.Summary)
	}
	// 但正文其它内容要留着
	if !strings.Contains(it.Summary, "活动负责人") {
		t.Fatalf("摘要应保留正文内容：%q", it.Summary)
	}
}

// TestSearchTextHidesContacts 验证搜索索引也不含联系方式。
//
// 搜索索引是公共可查的：手机号进了 search_text 就能被检索到人。
func TestSearchTextHidesContacts(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := contextBackg()

	a := realActivity()
	a.Description = "活动负责人李同学:15640845905，欢迎参加。"

	if _, err := svc.SubmitActivities(ctx, 570, "test", []ActivityInput{a}); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	it, _ := repo.FindByID(ctx, 1)

	if strings.Contains(it.SearchText, "15640845905") {
		t.Fatalf("搜索索引里不该出现手机号：%q", it.SearchText)
	}
}

// TestPayloadHasNoNongyuUserFields 验证 payload 里没有农屿用户档案字段。
//
// 这一半是「不能泄露」：payload 来自 icn，不该混入农屿用户表的东西。
func TestPayloadHasNoNongyuUserFields(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := contextBackg()

	if _, err := svc.SubmitActivities(ctx, 570, "test", []ActivityInput{realActivity()}); err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	it, _ := repo.FindByID(ctx, 1)

	var payload map[string]any
	json.Unmarshal(it.Payload, &payload)

	// 农屿用户档案的列名，一个都不该出现在 icn 的 payload 里
	forbidden := []string{
		"name", "realName", "nickname", "idCard", "id_card",
		"mobile", "email", "qq", // 注意 "qqs"（icn 的复数群号）不在此列
		"userId", "studentNo",
	}
	for _, k := range forbidden {
		if _, ok := payload[k]; ok {
			t.Fatalf("payload 不该包含农屿用户字段 %q", k)
		}
	}
}

// TestPostAuthorNeverRealName 验证帖子进流时作者名不是真名。
//
// 跨包规则在 internal/app 有专门测试；这里再从 feed 侧确认
// PostEvent 没有夹带真名的入口。
func TestPostAuthorNeverRealName(t *testing.T) {
	svc, repo := newHookService()
	ctx := contextBackg()

	// PostEvent 只接受 AuthorName（由装配层填昵称）。
	// 这里模拟「装配层正确填了昵称」的情况。
	if err := svc.SyncPost(ctx, PostEvent{
		ID:          1,
		Title:       "帖子",
		Body:        "正文",
		AuthorName:  "用户570", // 占位名，不是真名
		PublishedAt: time.Now(),
	}); err != nil {
		t.Fatalf("同步失败：%v", err)
	}

	items, _, _ := repo.List(ctx, Query{}, Cursor{}, 10)
	if len(items) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(items))
	}
	var payload map[string]any
	json.Unmarshal(items[0].Payload, &payload)
	if name, _ := payload["authorName"].(string); name != "用户570" {
		t.Fatalf("作者名应是占位名，实际 %q", name)
	}
}
