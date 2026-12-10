package app

// 隐私红线测试：公共流向不得出现真实姓名。
//
// ## 为什么这条测试必须存在
//
// `/feed` 是所有人可见的公共流。曾经它把 user_profiles.name（统一身份认证
// 下发的**真实姓名**）直接放进 payload.authorName，等于向全校公开用户身份。
//
// 这类问题靠 code review 抓不可靠——「查 name 补个名字」看起来非常合理。
// 所以用测试把规则钉死：展示名只能是 nickname 或占位名。

import (
	"strings"
	"testing"
)

// TestProfileDisplayNameNeverRealName 验证展示名不会是真名。
func TestProfileDisplayNameNeverRealName(t *testing.T) {
	const realName = "姚一飞"

	// 有 nickname → 用 nickname
	if got := profileDisplayName("小姚", 570); got != "小姚" {
		t.Fatalf("有昵称时应使用昵称，实际 %q", got)
	}

	// 无 nickname → 占位名，**不是真名**
	got := profileDisplayName("", 570)
	if got == realName {
		t.Fatal("昵称缺失时不得回退到真实姓名")
	}
	if got != "用户570" {
		t.Fatalf("昵称缺失时应返回占位名「用户570」，实际 %q", got)
	}
	// 占位名不能含真名的任何片段
	if strings.Contains(got, "姚") || strings.Contains(got, "一飞") {
		t.Fatalf("占位名不该包含真实姓名片段，实际 %q", got)
	}
}

// TestProfileDisplayNameTrimsWhitespace 验证空白昵称视为缺失。
func TestProfileDisplayNameTrimsWhitespace(t *testing.T) {
	for _, blank := range []string{"", "   ", "\t", "\n"} {
		if got := profileDisplayName(blank, 42); got != "用户42" {
			t.Fatalf("空白昵称 %q 应回退到占位名，实际 %q", blank, got)
		}
	}
}

// TestProfileDisplayNameKeepsNickname 验证昵称被原样保留
// （用户自己设的展示名不该被改写）。
func TestProfileDisplayNameKeepsNickname(t *testing.T) {
	cases := []string{"小姚", "Nongyu", "农屿用户", "🌱"}
	for _, nick := range cases {
		if got := profileDisplayName(nick, 1); got != nick {
			t.Fatalf("昵称 %q 应原样保留，实际 %q", nick, got)
		}
	}
}

// TestPlaceholderNameFormat 验证占位名格式稳定（客户端可能据此解析）。
func TestPlaceholderNameFormat(t *testing.T) {
	if got := placeholderName(570); got != "用户570" {
		t.Fatalf("占位名格式应为「用户<id>」，实际 %q", got)
	}
	// 占位名应可区分不同用户
	if placeholderName(1) == placeholderName(2) {
		t.Fatal("不同用户的占位名不该相同")
	}
}
