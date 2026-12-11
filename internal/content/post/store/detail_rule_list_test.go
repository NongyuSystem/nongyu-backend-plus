package store

// 类型配置快照（ListTypeRules）的守护测试。
//
// 这个接口是给客户端渲染发帖表单用的，两个实现（内存/PG）必须行为一致：
// 顺序、空字段表示、中文映射，任何一处不一致都会让客户端在
// 「本地开发正常、线上列表顺序变了」这类问题上耗很久。

import (
	"context"
	"testing"

	"nongyu-backend-plus/internal/content/post"
)

// 种子里四个类型都要出现，且按 sortOrder 升序。
func TestListTypeRules_SeedOrderAndNames(t *testing.T) {
	r := NewSeedDetailRules()
	got, err := r.ListTypeRules(context.Background())
	if err != nil {
		t.Fatalf("查询失败：%v", err)
	}
	if len(got) != 4 {
		t.Fatalf("应有 4 个内置类型，实际 %d", len(got))
	}

	want := []struct {
		code string
		name string
		sort int
	}{
		{"feedback", "反馈", 10},
		{"courtyard", "院子", 20},
		{"teacher_review", "教师评价", 30},
		{"course_review", "课程评价", 40},
	}
	for i, w := range want {
		if got[i].Code != w.code {
			t.Errorf("第 %d 个类型应为 %s，实际 %s（顺序错会导致客户端列表跳动）", i, w.code, got[i].Code)
		}
		if got[i].Name != w.name {
			t.Errorf("%s 的中文名应为 %s，实际 %q", w.code, w.name, got[i].Name)
		}
		if got[i].SortOrder != w.sort {
			t.Errorf("%s 的 sortOrder 应为 %d，实际 %d", w.code, w.sort, got[i].SortOrder)
		}
	}
}

// feedback / courtyard 没有专属字段，但必须是**空数组**而不是 nil。
//
// nil 会序列化成 JSON null，客户端得为「null 还是 []」多写一个判断。
func TestListTypeRules_NoFieldsIsEmptyArrayNotNull(t *testing.T) {
	r := NewSeedDetailRules()
	got, err := r.ListTypeRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range got {
		if tr.Code != "feedback" && tr.Code != "courtyard" {
			continue
		}
		if tr.Fields == nil {
			t.Errorf("%s 的 Fields 应为空切片而不是 nil（否则 JSON 是 null）", tr.Code)
		}
		if len(tr.Fields) != 0 {
			t.Errorf("%s 不应有字段规则，实际 %d 条", tr.Code, len(tr.Fields))
		}
	}
}

// 有规则的类型要把字段规则完整带出来（含中文 label）。
func TestListTypeRules_CarriesFieldRulesAndLabels(t *testing.T) {
	r := NewSeedDetailRules()
	got, err := r.ListTypeRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var tr *post.TypeRule
	for i := range got {
		if got[i].Code == "teacher_review" {
			tr = &got[i]
			break
		}
	}
	if tr == nil {
		t.Fatal("没找到 teacher_review")
	}
	if len(tr.Fields) != 3 {
		t.Fatalf("teacher_review 应有 3 个字段，实际 %d", len(tr.Fields))
	}

	// 按插入顺序：teacherName / courseName / rating。
	if tr.Fields[0].Field != "teacherName" || tr.Fields[0].Label != "教师姓名" {
		t.Errorf("第 1 个字段应为 teacherName/教师姓名，实际 %s/%s",
			tr.Fields[0].Field, tr.Fields[0].Label)
	}
	if tr.Fields[2].Field != "rating" || !tr.Fields[2].Required {
		t.Errorf("rating 应为必填，实际 %+v", tr.Fields[2])
	}
	if tr.Fields[2].MinValue == nil || *tr.Fields[2].MinValue != 1 {
		t.Errorf("rating 的 minValue 应为 1")
	}
}

// 顺序必须稳定：多次调用结果一致（map 遍历顺序随机，靠 sort 兜住）。
func TestListTypeRules_OrderIsStable(t *testing.T) {
	r := NewSeedDetailRules()
	first, err := r.ListTypeRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 20; round++ {
		got, err := r.ListTypeRules(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for i := range first {
			if got[i].Code != first[i].Code {
				t.Fatalf("第 %d 轮顺序变了：位置 %d 是 %s，期望 %s",
					round+1, i, got[i].Code, first[i].Code)
			}
		}
	}
}

// 没设中文名时返回空串（客户端回落内置文案），不报错。
func TestListTypeRules_EmptyNameAllowed(t *testing.T) {
	r := NewDetailRuleMemoryRepo()
	r.RegisterType(post.BoardFeedback)

	got, err := r.ListTypeRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("应有 1 个类型，实际 %d", len(got))
	}
	if got[0].Name != "" {
		t.Fatalf("未设 meta 时 name 应为空串，实际 %q", got[0].Name)
	}
	if got[0].SortOrder != 0 {
		t.Fatalf("未设 meta 时 sortOrder 应为 0，实际 %d", got[0].SortOrder)
	}
}
