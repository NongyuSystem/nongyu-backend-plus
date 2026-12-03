package login_test

// 账号安全类操作的纯校验测试（改密 / 绑定邮箱）。
//
// 只测不碰 IO 的部分：密码长度规则与邮箱格式。这两处一旦放松，
// 影响的是所有账号的凭据边界，值得单独守。

import (
	"strings"
	"testing"

	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/identity/login"
)

func TestValidateNewPassword(t *testing.T) {
	cases := []struct {
		name    string
		pw      string
		wantErr bool
	}{
		{"太短", "abc1234", true},
		{"空", "", true},
		{"恰好 8 位", "abcd1234", false},
		{"含中文 8 位", "密码密码密码密码", false},
		{"含换行", "abcd1234\n", true},
		{"含制表符", "abcd\t1234", true},
		// 上限按字节算：128 个汉字 = 384 字节，超过 128*4=512？不，384 < 512，
		// 所以 128 个汉字是合法的；这里用 600 字节来真正越过上限。
		{"过长", strings.Repeat("a", 600), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := login.ValidateNewPassword(c.pw)
			if c.wantErr && err == nil {
				t.Fatalf("%q 应被拒绝", c.pw)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("%q 应通过，实际 %v", c.pw, err)
			}
			if err != nil && identity.CodeOf(err) == "" {
				t.Fatalf("校验失败必须带统一错误码")
			}
		})
	}
}

func TestValidateEmailAddress(t *testing.T) {
	cases := []struct {
		email   string
		wantErr bool
	}{
		{"a@b.com", false},
		{"zhang.san+tag@stu.sicau.edu.cn", false},
		{"", true},
		{"noat", true},
		{"@b.com", true},
		{"a@", true},
		{"a@b", true},       // 域名无点
		{"a@b..com", true},  // 连续点
		{"a@@b.com", true},  // 两个 @
		{"a b@c.com", true}, // 含空格
		{"a@b.com\n", true}, // 含换行
	}
	for _, c := range cases {
		t.Run(c.email, func(t *testing.T) {
			err := login.ValidateEmailAddress(c.email)
			if c.wantErr && err == nil {
				t.Fatalf("%q 应被拒绝", c.email)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("%q 应通过，实际 %v", c.email, err)
			}
		})
	}
}
