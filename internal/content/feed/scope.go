package feed

// 二课活动的「参与范围」归一化。
//
// ## 上游的真实语义（实测 1208 条，2026-12-10 全量爬取）
//
// allowCollegeNames 有**明确的「全校」值**，不是靠长度表达：
//
//	["全校"]                      9 条   ← 显式全校，长度也是 1
//	["园艺学院"]                680 条   ← 单学院
//	[11 个学院]                 144 条   ← 多学院
//	[14 个学院]                 123 条
//	[30 个学院]                  24 条   ← 最多的一档
//	[76/77 个单位]                4 条   ← **含处室/研究所，异常**
//
// ## 一个已被推翻的错误假设
//
// 初版实现曾用「数组长度 ≥ 27 视为全校」来推断语义。这是**错的**：
//   - ["全校"] 长度为 1，会被判成「限定某个叫全校的学院」；
//   - 长度为 30 的 24 条是「30 个具体学院」，不是全校。
//
// 所以现在**只认显式值**，不再按长度猜。
//
// ## 异常数据拒绝入库
//
// 那 4 条 76/77 项的名单里混着「教务处」「保卫处」「校医院」
// 「后勤服务总公司」等非教学单位。它们到底是「全校可见」
// 还是「只对这些单位开放」，上游没有任何说明——**不猜**。
//
// 按维护者要求：这类无法确定语义的数据**直接不入库**，
// 由调用方记为 skipped 并给出原因，而不是塞进流里让消费方猜。

import (
	"strconv"
	"strings"
)

// 上游用来表达「不限范围」的显式值。
const wholeSchoolValue = "全校"

// ActivityScope 是一条活动的参与范围（已按上游显式语义归一）。
type ActivityScope struct {
	// WholeSchool 表示活动不限范围（上游给了 ["全校"] 或没给名单）。
	WholeSchool bool

	// Colleges 是限定的学院名（仅在 !WholeSchool 时有意义）。
	Colleges []string

	// Grades 是限定的年级（四位年份，如 "2026"）。
	// 空表示不限年级。
	//
	// 注意：allowClassNames 的实测值是年级而不是班级名，
	// 1208 条全部是 ["2023","2024","2025","2026"] 这种形态。
	Grades []string
}

// IsGrade 判断是否是年级（四位纯数字年份）。
func IsGrade(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 4 {
		return false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return false
	}
	return n >= 2000 && n <= 2100
}

// ErrAmbiguousScope 表示范围数据无法确定语义（例如名单里混着行政处室）。
//
// 返回这个错误时调用方应**跳过该条不入库**，而不是猜一个语义。
var ErrAmbiguousScope = errAmbiguousScope{}

type errAmbiguousScope struct{}

func (errAmbiguousScope) Error() string {
	return "feed: 活动范围含非教学单位，语义无法确定"
}

// NormalizeScope 把上游的原始名单归一成 ActivityScope。
//
// 规则（只认能确定的，不猜）：
//  1. 空名单 → 不限（没有限制条件就是人人可参加）
//  2. 恰好是 ["全校"] → 不限
//  3. 全部是学院名 → 限定这些学院
//  4. 含非学院单位（处室/研究所/公司）→ 返回 ErrAmbiguousScope，
//     由调用方跳过该条不入库
//
// 「是否是学院」用 collegeNames 参数判断，而不是在这里硬编码清单：
// 学院会随学校机构调整变化，硬编码等于把易变事实写死进代码。
// 调用方应传入从**上游 typeName/dataType** 或配置里得到的学院集合。
func NormalizeScope(collegeNames, classNames []string, knownColleges map[string]bool) (ActivityScope, error) {
	var sc ActivityScope

	colleges := cleanStrings(collegeNames)

	switch {
	case len(colleges) == 0:
		sc.WholeSchool = true
	case len(colleges) == 1 && colleges[0] == wholeSchoolValue:
		sc.WholeSchool = true
	default:
		// 逐项校验：全部必须是已知学院。
		// 有任一项不是 → 语义不明，拒绝入库。
		if knownColleges != nil {
			for _, c := range colleges {
				if !knownColleges[c] {
					return ActivityScope{}, ErrAmbiguousScope
				}
			}
		}
		sc.Colleges = colleges
	}

	// 年级：只收四位年份，非年份值忽略（不当作限制）
	for _, c := range cleanStrings(classNames) {
		if IsGrade(c) {
			sc.Grades = append(sc.Grades, c)
		}
	}

	return sc, nil
}

// AllowsCollege 判断该范围是否包含指定学院。
func (s ActivityScope) AllowsCollege(college string) bool {
	if s.WholeSchool {
		return true
	}
	college = strings.TrimSpace(college)
	if college == "" {
		// 不知道用户学院时不做排除：宁可多推也不要漏推。
		return true
	}
	for _, c := range s.Colleges {
		if c == college {
			return true
		}
	}
	return false
}

// AllowsGrade 判断该范围是否包含指定年级。
func (s ActivityScope) AllowsGrade(grade string) bool {
	if len(s.Grades) == 0 {
		return true
	}
	grade = strings.TrimSpace(grade)
	if grade == "" {
		return true
	}
	for _, g := range s.Grades {
		if g == grade {
			return true
		}
	}
	return false
}
