package user

// 请求体字段合法性校验。
//
// patchReq 的两个字段都是 *string（nil 表示「不修改」），之前 handler 只判 nil
// 不查内容，超长 QQ、非 http(s) 的 avatarUrl 会原样落库。这里收成纯函数，
// 风格与 internal/identity/flow/validate.go 一致：独立、可单测、不依赖 gin。

import (
	"fmt"
	"net/url"
	"strings"
)

const (
	maxNicknameLen  = 64
	maxQQLen        = 32
	maxAvatarURLLen = 2048
)

// ValidateNickname 校验可选的昵称指针（非 nil 时去空白不得为空且不超过 64 字符）。
func ValidateNickname(nickname *string) error {
	if nickname == nil {
		return nil
	}
	v := strings.TrimSpace(*nickname)
	if v == "" {
		return fmt.Errorf("nickname 不能为空白")
	}
	if len(v) > maxNicknameLen {
		return fmt.Errorf("nickname 超过 %d 字节", maxNicknameLen)
	}
	return nil
}

// ValidateExtras 校验 PATCH /identity/me/profile 的可写扩展字段。
//
// 两个指针都为 nil 表示「没有要改的字段」，视为合法（由 handler 决定后续行为）。
// 非 nil 时：QQ 去空白后须为数字且不超过长度上限；AvatarURL 须是绝对
// http/https URL，避免把 javascript: / data: 之类的形态存进画像。
func ValidateExtras(qq, avatarURL *string) error {
	if qq != nil {
		v := strings.TrimSpace(*qq)
		if v == "" {
			return fmt.Errorf("qq 不能为空白")
		}
		if len(v) > maxQQLen {
			return fmt.Errorf("qq 超过 %d 字符", maxQQLen)
		}
		for _, r := range v {
			if r < '0' || r > '9' {
				return fmt.Errorf("qq 只能是数字")
			}
		}
	}
	if avatarURL != nil {
		v := strings.TrimSpace(*avatarURL)
		if v == "" {
			return fmt.Errorf("avatarUrl 不能为空白")
		}
		if len(v) > maxAvatarURLLen {
			return fmt.Errorf("avatarUrl 超过 %d 字符", maxAvatarURLLen)
		}
		if strings.HasPrefix(v, DefaultAvatarPathPrefix) {
			return nil
		}
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("avatarUrl 必须是绝对 http/https URL 或内置默认头像路径")
		}
	}
	return nil
}

// 农屿扩展字段的长度上限。
//
// 选值依据：称号要在个人主页上显示而不换行（16 字足够），
// 标签是短描述（同 16 字），最多 10 个（再多就没有展示空间了）。
const (
	maxBadgeLen    = 16
	maxTagLen      = 16
	maxTagCount    = 10
	maxCoverURLLen = 512
)

// ValidateNongyuExtras 校验农屿扩展三项（封面 / 称号 / 公开标签）。
//
// 三项都用指针语义：nil = 不改（不校验），非 nil = 要写入（含空值 = 清空，
// 空值是合法的清空操作，不算错）。
//
// 为什么标签要逐项校验而不是只查总长：
// 单个标签超长会把排版撑坏，而总数超限会让主页塞满——
// 两种失败的表现不同，得分别挡住。
func ValidateNongyuExtras(coverURL, badge *string, tags *[]string) error {
	if coverURL != nil {
		v := strings.TrimSpace(*coverURL)
		// 空串是合法的「清空封面」。
		if v != "" {
			if len(v) > maxCoverURLLen {
				return fmt.Errorf("coverUrl 超过 %d 字符", maxCoverURLLen)
			}
			u, err := url.Parse(v)
			if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
				return fmt.Errorf("coverUrl 必须是绝对 http/https URL")
			}
		}
	}

	if badge != nil {
		v := strings.TrimSpace(*badge)
		// 空串是合法的「取消称号」。
		if len([]rune(v)) > maxBadgeLen {
			return fmt.Errorf("badge 超过 %d 字", maxBadgeLen)
		}
	}

	if tags != nil {
		list := *tags
		if len(list) > maxTagCount {
			return fmt.Errorf("publicTags 最多 %d 个", maxTagCount)
		}
		seen := make(map[string]struct{}, len(list))
		for _, t := range list {
			v := strings.TrimSpace(t)
			if v == "" {
				return fmt.Errorf("publicTags 不能含空白标签")
			}
			if len([]rune(v)) > maxTagLen {
				return fmt.Errorf("标签 %q 超过 %d 字", v, maxTagLen)
			}
			// 去重：重复标签在展示上只会显得像 bug，没有表达价值。
			if _, dup := seen[v]; dup {
				return fmt.Errorf("publicTags 含重复标签 %q", v)
			}
			seen[v] = struct{}{}
		}
	}
	return nil
}
