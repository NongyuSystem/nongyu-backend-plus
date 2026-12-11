package user

import "testing"

func strPtr(s string) *string { return &s }

// tagsPtr 造一个标签切片的指针（农屿扩展用）。
func tagsPtr(tags ...string) *[]string { return &tags }

// 农屿扩展三项的校验边界。
func TestValidateNongyuExtras(t *testing.T) {
	cases := []struct {
		name     string
		coverURL *string
		badge    *string
		tags     *[]string
		wantErr  bool
	}{
		{"全 nil 不校验", nil, nil, nil, false},
		{"空值合法（清空）", strPtr(""), strPtr(""), tagsPtr(), false},

		{"封面正常", strPtr("https://cdn.example.com/a.jpg"), nil, nil, false},
		{"封面非 http", strPtr("javascript:alert(1)"), nil, nil, true},
		{"封面缺 host", strPtr("https://"), nil, nil, true},
		{"封面超长", strPtr("https://cdn.example.com/" + longString(600)), nil, nil, true},

		{"称号正常", nil, strPtr("学霸"), nil, false},
		{"称号 16 字边界", nil, strPtr("一二三四五六七八九十一二三四五六"), nil, false},
		{"称号 17 字超限", nil, strPtr("一二三四五六七八九十一二三四五六七"), nil, true},

		{"标签正常", nil, nil, tagsPtr("篮球", "考研"), false},
		{"标签 10 个边界", nil, nil, tagsPtr(
			"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"), false},
		{"标签 11 个超限", nil, nil, tagsPtr(
			"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"), true},
		{"标签含空白", nil, nil, tagsPtr("篮球", "  "), true},
		{"标签重复", nil, nil, tagsPtr("篮球", "篮球"), true},
		{"标签单个超长", nil, nil, tagsPtr("一二三四五六七八九十一二三四五六七"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateNongyuExtras(c.coverURL, c.badge, c.tags)
			if (err != nil) != c.wantErr {
				t.Fatalf("wantErr=%v，实际 err=%v", c.wantErr, err)
			}
		})
	}
}

// longString 造一个指定长度的 ASCII 字符串（用于触发超长校验）。
func longString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestValidateExtras(t *testing.T) {
	cases := []struct {
		name      string
		qq        *string
		avatarURL *string
		wantErr   bool
	}{
		{"都不改（两个 nil）", nil, nil, false},
		{"合法 QQ", strPtr("1473443474"), nil, false},
		{"QQ 带前后空白", strPtr("  1473443474  "), nil, false},
		{"合法头像 URL", nil, strPtr("https://cdn.example.com/a.png"), false},
		{"http 也可", nil, strPtr("http://cdn.example.com/a.png"), false},
		{"两个都合法", strPtr("12345"), strPtr("https://x.com/a.png"), false},
		{"QQ 空白", strPtr("   "), nil, true},
		{"QQ 含字母", strPtr("123abc"), nil, true},
		{"QQ 超长", strPtr(string(make([]byte, maxQQLen+1))), nil, true},
		{"头像空白", nil, strPtr("  "), true},
		{"头像相对路径", nil, strPtr("/a.png"), true},
		{"头像 javascript:", nil, strPtr("javascript:alert(1)"), true},
		{"头像 data:", nil, strPtr("data:image/png;base64,AAA"), true},
		{"头像无 host", nil, strPtr("https:///a.png"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateExtras(tc.qq, tc.avatarURL)
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v got err=%v", tc.wantErr, err)
			}
		})
	}
}
