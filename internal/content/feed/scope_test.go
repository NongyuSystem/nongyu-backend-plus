package feed

// 参与范围语义的测试。
//
// 用例的值全部来自 1208 条真实数据的实际分布。
//
// ## 一条被推翻的旧假设
//
// 初版曾用「数组长度 ≥ 27 视为全校」。实测证明那是错的：
// `["全校"]` 长度只有 1，而长度 30 的是「30 个具体学院」。
// 现在只认显式值，下面的测试锁住这一点。

import (
	"errors"
	"fmt"
	"testing"
)

func mkUnits(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("单位%d", i)
	}
	return out
}

// TestNormalizeScopeExplicitWholeSchool 验证 ["全校"] 被识别为不限。
//
// 这是最关键的用例：该值长度为 1，任何按长度判断的实现都会判错。
func TestNormalizeScopeExplicitWholeSchool(t *testing.T) {
	sc, err := NormalizeScope([]string{"全校"}, nil, KnownColleges())
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if !sc.WholeSchool {
		t.Fatal(`["全校"] 应被识别为不限范围`)
	}
	if !sc.AllowsCollege("任意学院") {
		t.Fatal("全校活动应允许任意学院")
	}
}

// TestNormalizeScopeSingleCollege 验证单学院限定。
func TestNormalizeScopeSingleCollege(t *testing.T) {
	sc, err := NormalizeScope([]string{"园艺学院"}, nil, KnownColleges())
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if sc.WholeSchool {
		t.Fatal("单学院不该被当成全校")
	}
	if !sc.AllowsCollege("园艺学院") {
		t.Fatal("应允许该学院")
	}
	if sc.AllowsCollege("理学院") {
		t.Fatal("不该允许其它学院")
	}
}

// TestNormalizeScopeManyCollegesNotWholeSchool 验证「30 个学院」不是全校。
//
// 旧实现会把长度 ≥ 27 的当成全校，这条测试专门防止回退到那个错误。
func TestNormalizeScopeManyCollegesNotWholeSchool(t *testing.T) {
	known := KnownColleges()
	// 取 30 个已知学院
	all := make([]string, 0, 30)
	for c := range known {
		all = append(all, c)
		if len(all) == 30 {
			break
		}
	}
	if len(all) < 30 {
		t.Skipf("已知学院只有 %d 个，跳过", len(all))
	}

	sc, err := NormalizeScope(all, nil, known)
	if err != nil {
		t.Fatalf("全是合法学院不该报错：%v", err)
	}
	if sc.WholeSchool {
		t.Fatalf("列出 %d 个具体学院不该被当成全校", len(all))
	}
	if len(sc.Colleges) != 30 {
		t.Fatalf("应保留 30 个学院，实际 %d", len(sc.Colleges))
	}
}

// TestNormalizeScopeEmptyIsWholeSchool 验证空名单视为不限。
func TestNormalizeScopeEmptyIsWholeSchool(t *testing.T) {
	for _, in := range [][]string{nil, {}, {"", "  "}} {
		sc, err := NormalizeScope(in, nil, KnownColleges())
		if err != nil {
			t.Fatalf("空名单不该报错：%v", err)
		}
		if !sc.WholeSchool {
			t.Fatalf("空名单 %v 应视为不限", in)
		}
	}
}

// TestNormalizeScopeRejectsNonCollegeUnits 是维护者要求的行为：
// 含非教学单位的名单**拒绝入库**，不猜语义。
func TestNormalizeScopeRejectsNonCollegeUnits(t *testing.T) {
	// 真实样本：76/77 项的名单里混着「教务处」「校医院」
	bad := []string{"园艺学院", "教务处", "保卫处", "校医院"}
	_, err := NormalizeScope(bad, nil, KnownColleges())
	if err == nil {
		t.Fatal("含行政处室应返回错误（拒绝入库）")
	}
	if !errors.Is(err, ErrAmbiguousScope) {
		t.Fatalf("应返回 ErrAmbiguousScope，实际 %v", err)
	}
}

// TestNormalizeScopeRealAnomalyData 用真实的 4 条异常数据形态验证。
func TestNormalizeScopeRealAnomalyData(t *testing.T) {
	// 真实样本开头几项（后面是更多的学院与处室）
	real := []string{
		"国际交流合作处", "艺术与传媒学院", "建筑与城乡规划学院",
		"草业科技学院", "党委统战部", "教务处", "校医院",
	}
	if _, err := NormalizeScope(real, nil, KnownColleges()); err == nil {
		t.Fatal("真实异常数据应被拒绝入库")
	}
}

// TestNormalizeScopeGrades 验证 allowClassNames 被识别为年级。
func TestNormalizeScopeGrades(t *testing.T) {
	sc, err := NormalizeScope([]string{"园艺学院"}, []string{"2023", "2024", "2025", "2026"}, KnownColleges())
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(sc.Grades) != 4 {
		t.Fatalf("应识别出 4 个年级，实际 %v", sc.Grades)
	}
	if !sc.AllowsGrade("2025") {
		t.Fatal("应允许 2025 级")
	}
	if sc.AllowsGrade("2019") {
		t.Fatal("不该允许 2019 级")
	}
}

// TestNormalizeScopeIgnoresNonYearClassNames 验证非年份的班级名被忽略。
func TestNormalizeScopeIgnoresNonYearClassNames(t *testing.T) {
	sc, err := NormalizeScope([]string{"园艺学院"}, []string{"2025级1班", "计算机2班"}, KnownColleges())
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(sc.Grades) != 0 {
		t.Fatalf("非四位年份不该被当成年级，实际 %v", sc.Grades)
	}
	if !sc.AllowsGrade("2020") {
		t.Fatal("无年级限制时应允许任何年级")
	}
}

// TestAllowsCollegeUnknownUser 验证不知道用户学院时放行。
func TestAllowsCollegeUnknownUser(t *testing.T) {
	sc, _ := NormalizeScope([]string{"园艺学院"}, nil, KnownColleges())
	if !sc.AllowsCollege("") {
		t.Fatal("用户学院未知时应放行，不该排除")
	}
}

// TestKnownCollegesIncludesRareOnes 验证少见但确实是学院的也在清单里。
//
// 马克思主义学院 / 远程与继续教育学院 / 产业创新学院 在真实数据里
// 出现次数少（<100），但它们是合法学院，不能被判成异常。
func TestKnownCollegesIncludesRareOnes(t *testing.T) {
	known := KnownColleges()
	for _, c := range []string{"马克思主义学院", "远程与继续教育学院", "产业创新学院"} {
		if !known[c] {
			t.Fatalf("%s 应被认作学院", c)
		}
	}
}

// TestNormalizeScopeNilKnownColleges 验证不传学院集合时跳过校验。
//
// 这是给「只想知道是否全校」的调用方用的：不做严格校验。
func TestNormalizeScopeNilKnownColleges(t *testing.T) {
	sc, err := NormalizeScope([]string{"随便什么名字"}, nil, nil)
	if err != nil {
		t.Fatalf("不传学院集合时不该校验：%v", err)
	}
	if sc.WholeSchool {
		t.Fatal("非全校值仍应是限定范围")
	}
}
