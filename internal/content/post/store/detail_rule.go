package store

import (
	"context"
	"sort"
	"sync"

	"nongyu-backend-plus/internal/content/post"
)

// DetailRuleMemoryRepo 是 DetailRuleRepo 的内存实现。
//
// 内存版用于单测与「没配 DATABASE_URL」的本地开发。它的行为必须与
// PG 版一致：**没有规则行的类型返回空切片而不是 nil，也不报错**——
// 「这个类型没有专属字段」是合法状态，不是错误。
type DetailRuleMemoryRepo struct {
	mu sync.RWMutex
	// rules 按类型分组；内层保持插入顺序（对校验顺序无影响，但对测试可读）。
	rules map[post.Board][]post.DetailRule
	// types 是「已登记类型」集合。
	//
	// 必须单独存：feedback/courtyard 是合法类型但**没有规则行**，
	// 若用「有规则行」推断是否已登记，它们会被误判成未登记。
	types map[post.Board]bool
	// meta 存类型的中文名与排序权重，供 ListTypeRules 用。
	//
	// 单独一张表而不是并进 types：types 只表达「是否登记」，
	// 把展示属性混进去会让那个 map 承担两种语义。
	meta map[post.Board]typeMeta
}

// typeMeta 是类型的展示属性（与 post_types 表的 name / sort_order 对应）。
type typeMeta struct {
	name      string
	sortOrder int
}

// NewDetailRuleMemoryRepo 构造空的内存规则仓库。
func NewDetailRuleMemoryRepo() *DetailRuleMemoryRepo {
	return &DetailRuleMemoryRepo{
		rules: map[post.Board][]post.DetailRule{},
		types: map[post.Board]bool{},
		meta:  map[post.Board]typeMeta{},
	}
}

// SetTypeMeta 设置类型的中文名与排序权重（对应 post_types 的 name / sort_order）。
//
// 单独一个方法而不是并进 RegisterType：后者只表达「登记了」，
// 中文名是可选的展示属性——不设时 ListTypeRules 返回空 name，
// 客户端回落到内置文案。
func (r *DetailRuleMemoryRepo) SetTypeMeta(board post.Board, name string, sortOrder int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meta[board] = typeMeta{name: name, sortOrder: sortOrder}
}

// ListTypeRules 实现 DetailRuleRepo：返回全部已登记类型及其规则。
//
// 按 sortOrder 升序（同序时按 code 字典序），与 PG 版的 ORDER BY 一致——
// 两个实现顺序不同会让单测与线上表现不一致，很难查。
func (r *DetailRuleMemoryRepo) ListTypeRules(_ context.Context) ([]post.TypeRule, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]post.TypeRule, 0, len(r.types))
	for board := range r.types {
		m := r.meta[board]
		// 必须显式 make 空切片而不是靠 append(nil, ...)：
		// 后者在源为空时返回 nil，JSON 序列化成 null，
		// 客户端得为「null 还是 []」多写一个判断。
		fields := make([]post.DetailRule, 0, len(r.rules[board]))
		fields = append(fields, r.rules[board]...)
		out = append(out, post.TypeRule{
			Code:      string(board),
			Name:      m.name,
			SortOrder: m.sortOrder,
			Fields:    fields,
		})
	}

	// map 遍历顺序随机，必须显式排序，否则客户端列表每次刷新都可能变。
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

// RegisterType 登记一个类型（即使它没有专属字段）。
func (r *DetailRuleMemoryRepo) RegisterType(board post.Board) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.types[board] = true
}

// KnownType 实现 DetailRuleRepo。
func (r *DetailRuleMemoryRepo) KnownType(_ context.Context, board post.Board) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.types[board], nil
}

// Set 登记某类型的全部规则（测试/种子数据用）。同时把该类型标为已登记。
func (r *DetailRuleMemoryRepo) Set(board post.Board, rules []post.DetailRule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules[board] = append([]post.DetailRule(nil), rules...)
	r.types[board] = true
}

// KnownType 实现 DetailRuleRepo：内存版以「是否 Set 过」为准。
//
// 注意 feedback/courtyard 在内存种子里也**没有**规则行，但它们必须算「已登记」。
// 所以单独维护一个 types 集合，而不是用「有规则行」推断。

func (r *DetailRuleMemoryRepo) RulesFor(_ context.Context, board post.Board) ([]post.DetailRule, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := r.rules[board]
	if out == nil {
		// 返回空切片而不是 nil：调用方据此判断「没有规则」，
		// nil 与空切片在 len() 上等价，但空切片更不容易被误当成「错误」。
		return []post.DetailRule{}, nil
	}
	return append([]post.DetailRule(nil), out...), nil
}

// NewSeedDetailRules 返回带上内置四种类型的内存规则仓库（与迁移里的种子一致）。
//
// 为什么代码里要复制一份迁移的种子数据：本地开发/单测常常不连库，
// 若只有迁移里有种子，代码路径就永远测不到「有规则」的情形。
// 两处一致由 TestSeedMatchesMigration 守着。
func NewSeedDetailRules() *DetailRuleMemoryRepo {
	r := NewDetailRuleMemoryRepo()

	r.Set(post.BoardTeacherReview, []post.DetailRule{
		{Field: "teacherName", ValueType: "string", Required: true, MinLen: 1, MaxLen: 64, Label: "教师姓名"},
		{Field: "courseName", ValueType: "string", Required: true, MinLen: 1, MaxLen: 128, Label: "课程名称"},
		{Field: "rating", ValueType: "int", Required: true, MinValue: floatPtr(1), MaxValue: floatPtr(5), Label: "评分（1-5）"},
	})
	r.Set(post.BoardCourseReview, []post.DetailRule{
		{Field: "courseName", ValueType: "string", Required: true, MinLen: 1, MaxLen: 128, Label: "课程名称"},
		// 授课教师选填：有些课（如通识大课）学生记不住具体老师。
		{Field: "teacherName", ValueType: "string", Required: false, MinLen: 1, MaxLen: 64, Label: "授课教师"},
		// 评分选填（2026-11-23）：用户只想留言时不必打星；不打星的 detail 不含 rating。
		{Field: "rating", ValueType: "int", Required: false, MinValue: floatPtr(1), MaxValue: floatPtr(5), Label: "评分（1-5）"},
	})
	// feedback / courtyard：已登记但**不设规则行** → 它们的 detail 必须为空。
	r.RegisterType(post.BoardFeedback)
	r.RegisterType(post.BoardCourtyard)

	// 类型中文名与排序，与迁移 0009 的种子保持一致
	// （name / sort_order 逐字对齐，由 TestSeedMatchesMigration 守着）。
	r.SetTypeMeta(post.BoardFeedback, "反馈", 10)
	r.SetTypeMeta(post.BoardCourtyard, "院子", 20)
	r.SetTypeMeta(post.BoardTeacherReview, "教师评价", 30)
	r.SetTypeMeta(post.BoardCourseReview, "课程评价", 40)
	return r
}

func floatPtr(v float64) *float64 { return &v }

// 编译期确认。
var _ post.DetailRuleRepo = (*DetailRuleMemoryRepo)(nil)
