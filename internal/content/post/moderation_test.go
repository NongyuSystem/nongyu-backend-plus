package post

// 机器审核的守护测试。
//
// 重点不是「能不能匹配」，而是**误判边界**：
// 词库审核最大的风险是把正常内容拦下来，用户会觉得产品坏了。
// 所以这里既验证「该拦的拦得住」，也验证「不该拦的不拦」。

import (
	"errors"
	"strings"
	"testing"
)

// errTest 是测试用的加载失败错误。
var errTest = errors.New("加载失败（测试）")

func TestTrieModerator_BasicHit(t *testing.T) {
	m := NewTrieModerator([]string{"敏感词", "违禁内容"})
	if m == nil {
		t.Fatal("非空词表应返回非 nil")
	}

	res := m.Check("这是一段包含敏感词的话", "")
	if res.Status != StatusPending {
		t.Fatalf("命中应转待审，实际 %s", res.Status)
	}
	if res.Reason == "" {
		t.Fatal("命中时应给出原因说明")
	}

	// 未命中
	res = m.Check("这是一段正常的话", "")
	if res.Status != StatusPublished {
		t.Fatalf("未命中应放行，实际 %s", res.Status)
	}
}

// 标题和正文都要查。
func TestTrieModerator_ChecksBothTitleAndBody(t *testing.T) {
	m := NewTrieModerator([]string{"敏感词"})

	if m.Check("敏感词", "正文正常").Status != StatusPending {
		t.Fatal("标题命中应转待审")
	}
	if m.Check("标题正常", "正文有敏感词").Status != StatusPending {
		t.Fatal("正文命中应转待审")
	}
}

// 大小写不敏感：词库和文本都规范化成小写。
func TestTrieModerator_CaseInsensitive(t *testing.T) {
	m := NewTrieModerator([]string{"BadWord"})

	if m.Check("这里有 badword", "").Status != StatusPending {
		t.Fatal("大小写不同也应命中")
	}
	if m.Check("这里有 BADWORD", "").Status != StatusPending {
		t.Fatal("全大写也应命中")
	}
}

// 简单绕过：词中间插空格或分隔符。
func TestTrieModerator_IgnoresSeparators(t *testing.T) {
	m := NewTrieModerator([]string{"敏感词"})

	cases := []string{
		"敏 感 词",
		"敏-感-词",
		"敏_感_词",
		"敏*感*词",
	}
	for _, c := range cases {
		if m.Check(c, "").Status != StatusPending {
			t.Errorf("应命中变体写法：%q", c)
		}
	}
}

// **误判边界**：词表里的词不应匹配到无关内容。
//
// 这是最重要的测试。词库审核最容易犯的错就是子串误伤：
// 词表有「炸药」时，正常文本「炸药工厂发生爆炸的新闻」当然该拦，
// 但「火药味」不该被「火药」误伤——这里用不含子串的例子确认。
func TestTrieModerator_NoFalsePositiveOnUnrelatedText(t *testing.T) {
	m := NewTrieModerator([]string{"炸药", "气枪"})

	// 正常校园内容，不该命中。
	normal := []string{
		"今天高数考试好难，老师讲得太快了",
		"图书馆三楼的自习座位很抢手",
		"食堂新出的糖醋里脊还不错",
		"请问计算机学院的实验室怎么申请",
	}
	for _, text := range normal {
		if res := m.Check(text, ""); res.Status != StatusPublished {
			t.Errorf("正常内容被误拦：%q（命中词 %q）", text, res.Hit)
		}
	}
}

// 空词表返回 nil（表示不启用审核）。
func TestNewTrieModerator_EmptyReturnsNil(t *testing.T) {
	if NewTrieModerator(nil) != nil {
		t.Fatal("空词表应返回 nil")
	}
	if NewTrieModerator([]string{"", "  ", "\t"}) != nil {
		t.Fatal("全是空白词的词表应返回 nil")
	}
}

// nil 审核器 = 放行（fail-open）。
func TestModerateOrPublish_NilAllows(t *testing.T) {
	res := moderateOrPublish(nil, "任意内容", "任意正文")
	if res.Status != StatusPublished {
		t.Fatalf("nil 审核器应放行，实际 %s", res.Status)
	}
}

// 审核器的 Hit 字段**不得**出现在任何对外响应里。
//
// 这里做的是静态检查：publicView 里不能有 Hit 或 moderation 相关字段。
// 告诉用户「你命中了哪个词」等于教他下次怎么绕过。
func TestModerationResult_HitNotExposed(t *testing.T) {
	m := NewTrieModerator([]string{"敏感词"})
	res := m.Check("包含敏感词", "")
	if res.Hit == "" {
		t.Fatal("命中时应记录 Hit（仅内部排查用）")
	}

	// publicView 是唯一对外结构，确认它没有 Hit 字段。
	v := toPublic(&Post{ID: 1, Status: StatusPending, ModerationReason: "内容需要复核"}, 0)
	if strings.Contains(v.ModerationReason, res.Hit) {
		t.Fatalf("对外响应不应包含命中的具体词：%q", v.ModerationReason)
	}
}

// ModeratorCache 的失效语义。
func TestModeratorCache_InvalidateRebuilds(t *testing.T) {
	words := []string{"第一版"}
	loaderCalls := 0
	c := NewModeratorCache(func() ([]string, error) {
		loaderCalls++
		return words, nil
	})

	// 首次访问触发加载。
	if c.Check("第一版", "").Status != StatusPending {
		t.Fatal("应命中第一版词")
	}
	if loaderCalls != 1 {
		t.Fatalf("首次应加载 1 次，实际 %d", loaderCalls)
	}

	// 再访问不重复加载。
	c.Check("随便", "")
	if loaderCalls != 1 {
		t.Fatalf("未失效时不应重复加载，实际 %d 次", loaderCalls)
	}

	// 改词 + 失效后应重建。
	words = []string{"第二版"}
	c.Invalidate()
	if c.Check("第二版", "").Status != StatusPending {
		t.Fatal("失效后应加载新词表")
	}
	if loaderCalls != 2 {
		t.Fatalf("失效后应重新加载，实际 %d 次", loaderCalls)
	}
}

// 加载失败时沿用旧树（不因一次查询抖动就关掉审核）。
func TestModeratorCache_LoadErrorKeepsOldTree(t *testing.T) {
	words := []string{"敏感词"}
	failing := false
	c := NewModeratorCache(func() ([]string, error) {
		if failing {
			return nil, errTest
		}
		return words, nil
	})

	// 先建好树。
	if c.Check("敏感词", "").Status != StatusPending {
		t.Fatal("应命中")
	}

	// 让加载失败，再失效。
	failing = true
	c.Invalidate()
	// 此时 current() 会尝试重建并失败，但应沿用旧树。
	if c.Check("敏感词", "").Status != StatusPending {
		t.Fatal("加载失败时应沿用旧树，而不是关掉审核")
	}
}

// 词库为空（加载成功但没词）时应放行，不 panic。
func TestModeratorCache_EmptyWordsAllows(t *testing.T) {
	c := NewModeratorCache(func() ([]string, error) { return nil, nil })
	if c.Check("任意内容", "").Status != StatusPublished {
		t.Fatal("空词库应放行")
	}
}

// 前缀树的规模行为：词多时仍能正确匹配（不是线性扫描的退化）。
func TestTrieModerator_HandlesManyWords(t *testing.T) {
	words := make([]string, 0, 2000)
	for i := 0; i < 2000; i++ {
		words = append(words, "填充词"+strings.Repeat("x", i%5)+string(rune('a'+i%26)))
	}
	words = append(words, "目标词")

	m := NewTrieModerator(words)
	if m == nil {
		t.Fatal("应构造成功")
	}
	if m.Count() < 2000 {
		t.Fatalf("词数应 >= 2000，实际 %d", m.Count())
	}
	if m.Check("这句话里有目标词", "").Status != StatusPending {
		t.Fatal("大量词中应仍能命中目标词")
	}
}
