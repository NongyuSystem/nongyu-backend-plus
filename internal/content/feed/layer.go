package feed

// 内容流的分层排序（A 方案）。
//
// ## 为什么是「离散分层」而不是「连续打分」
//
// 需求是「报名截止前 20 分钟最活跃，之后衰减」。听起来像打分，但连续分数
// 会破坏游标翻页：分数随时间变化，用户翻到第 3 页时第 1 页那些行的分数
// 已经变了，它们可能重新排到用户前面——用户会看到重复条目。
//
// 这个 bug 只在「翻页较慢」时出现，线上极难复现。所以改用离散层：
//
//	游标 = (layer, feed_at, id)
//
// layer 是离散值，在两次请求之间不会变（除非跨过 20 分钟边界，那时
// 该条目**上移**，用户在新一轮列表顶部看到它，而不是在翻页中途插入）。
//
// ## 衰减体现在哪
//
// 衰减不是连续曲线，而是「从一个层掉到另一个层」：
//
//	层1（最活跃）→ 层2（常规）→ 层3（已截止，下沉）→ 不展示
//
// 用户在列表里看到的是「活跃的在前，快截止的更前，截止的沉底」，
// 这比连续分数的差别感知更强，也更好解释。

import (
	"strings"
	"time"

	"nongyu-backend-plus/internal/platform/biztime"
)

// Layer 是内容在流里的层级。值越小越靠前。
//
// 与 SQL 里的 CASE 表达式必须逐字对应（见 store/feed_pg.go 的 layerExpr）。
type Layer int

const (
	// LayerPinned 置顶通知。绝对最前，不受时间影响。
	LayerPinned Layer = 0
	// LayerHot 二课帖且报名即将截止（20 分钟内）。
	//
	// 「最活跃」——用户此刻最该看到的就是「再不报名就没了」的帖子。
	LayerHot Layer = 1
	// LayerNormal 常规内容：未截止的二课帖、通知、帖子、活动。
	LayerNormal Layer = 2
	// LayerCold 已截止但还在 24 小时内的二课帖。
	//
	// 下沉但仍可见：刚过期的帖子对「我是不是错过了」仍有信息价值。
	LayerCold Layer = 3
)

// 分层阈值。
const (
	// hotWindow 是「最活跃」窗口：报名截止前 20 分钟。
	hotWindow = 20 * time.Minute
	// coldKeep 是已截止内容的保留期：超过这个时间且无搜索时不展示。
	coldKeep = 24 * time.Hour
)

// LayerOf 计算一条内容的层。
//
// 判定顺序很重要：
//  1. 置顶优先——不管多旧的置顶通知都在最前；
//  2. 只有二课帖参与「活跃/已截止」判定（其它来源没有报名截止概念）；
//  3. 其余归常规。
//
// now 由调用方传入（注入时钟），保证同一批查询用同一个"现在"。
func LayerOf(it *Item, now time.Time) Layer {
	if it == nil {
		return LayerNormal
	}
	if it.Pinned {
		return LayerPinned
	}
	if it.SourceType != SourceSecondclassPost || it.SignupEndAt == nil {
		// 没有报名截止时间的二课帖按常规处理：
		// 可能是数据缺失，不该因此被判成「已过期」而隐藏。
		return LayerNormal
	}

	left := it.SignupEndAt.Sub(now)
	switch {
	case left > 0 && left <= hotWindow:
		return LayerHot
	case left > 0:
		return LayerNormal
	case -left <= coldKeep:
		return LayerCold
	default:
		// 已截止超过 24 小时：调用方应据此决定是否展示（无搜索时不展示）。
		// 这里仍返回 LayerCold，由 ShouldShow 决定是否过滤。
		return LayerCold
	}
}

// ShouldShow 判断一条内容此刻是否应该出现在列表里。
//
// hasKeyword 是**关键参数**：搜索结果不做过期过滤。
//
// 为什么：
//   - 无搜索 = 推荐场景 → 只给用户「现在还能用的」，过期内容纯噪音；
//   - 有搜索 = 检索场景 → 用户明确在找某样东西，可能是历史活动，
//     把它藏起来会让搜索"搜不到明明存在的内容"。
func ShouldShow(it *Item, now time.Time, hasKeyword bool) bool {
	if it == nil {
		return false
	}
	if hasKeyword {
		// 检索模式：什么都给（delete 与过期由 repo 层另判）
		return true
	}
	// 推荐模式：已截止超过 24 小时的二课帖不展示
	if it.SourceType != SourceSecondclassPost || it.SignupEndAt == nil {
		return true
	}
	return it.SignupEndAt.Add(coldKeep).After(now)
}

// 上游时间格式（2026-12-10 用真实账号实测确认，不是推测）
//
// **两个接口的格式不同，必须都支持**：
//
//	老接口 getActivityByName（/query/solrAct/）：
//	    "2018-04-19 23:30:00.0"      ← 21 字符，带 .0 后缀
//	新接口 getUserSchoolActList / getActDetail（/act/actInfo/）：
//	    "2026-12-10 10:00:00"        ← 19 字符，无后缀
//
// 两者都不带时区（校内系统，东八区语义）。
//
// 为什么只认这两种而不做「宽容多格式」：
// 宽松匹配会让「格式又变了」这件事被静默吞掉——解析出错误时刻比解析失败更糟，
// 因为错误时刻会被拿去判「是否已截止」，导致内容被误隐藏或误加速。
// 宁可解析失败（该条不判层、不过滤），也不要猜。
var actTimeLayouts = []struct {
	layout string
	length int
	// dotAt 是小数点应在的下标；-1 表示该格式没有小数点。
	dotAt int
}{
	{"2006-01-02 15:04:05.0", 21, 19},
	{"2006-01-02 15:04:05", 19, -1},
}

// ParseActTime 解析二课接口里的时间字段，支持上述两种实测格式。
//
// 空值返回 (零值, false)，由调用方按「无此时间」处理（不判层、不过滤）。
func ParseActTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return time.Time{}, false
	}

	for _, f := range actTimeLayouts {
		// 先卡长度与分隔符，再交给 ParseInLocation。
		// 这样「格式漂移」会明确失败，而不是被 Go 的宽松解析接受。
		if len(s) != f.length {
			continue
		}
		if s[10] != ' ' {
			continue
		}
		if f.dotAt >= 0 && s[f.dotAt] != '.' {
			continue
		}
		if t, err := time.ParseInLocation(f.layout, s, biztime.Zone); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// DecayWeight 返回一条内容此刻的「活跃度权重」（0~1）。
//
// 注意：这个函数**不参与排序**（排序用离散 Layer，见文件头说明），
// 它的用途是：
//   - 前端展示「即将截止」的视觉强度；
//   - 推送时判断该不该因为临近截止而破例（配合 tasks 的 ShouldPush）。
//
// 保留它与 LayerOf 并存是刻意的：展示层需要连续值，排序层需要离散值。
func DecayWeight(it *Item, now time.Time) float64 {
	if it == nil || it.SignupEndAt == nil || it.SourceType != SourceSecondclassPost {
		return 1.0
	}
	left := it.SignupEndAt.Sub(now)
	switch {
	case left <= 0:
		// 已截止：24 小时内从 0.3 线性降到 0.01
		over := -left
		if over >= coldKeep {
			return 0.01
		}
		ratio := float64(over) / float64(coldKeep)
		return 0.3 - 0.29*ratio
	case left <= hotWindow:
		return 1.0
	case left <= 2*time.Hour:
		return 0.9 - 0.2*(float64(left-hotWindow)/float64(2*time.Hour-hotWindow))
	case left <= 24*time.Hour:
		return 0.7 - 0.3*(float64(left-2*time.Hour)/float64(22*time.Hour))
	default:
		return 0.4
	}
}
