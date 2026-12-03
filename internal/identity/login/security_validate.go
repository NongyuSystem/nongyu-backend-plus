package login

// 本文件放账号安全类操作的**纯校验**（不碰 IO），便于直接单测。

import (
	"strings"

	"nongyu-backend-plus/internal/identity"
)

// MinPasswordLength / MaxPasswordLength 是农屿账密的长度区间。
//
// 下限 8：本仓没有「必须含大小写数字符号」这类组合规则（那类规则在实践里
// 换来的是 Password1! 这样的可预测密码），改为只卡长度下限。
// 上限 128：挡住「拿一个几 MB 的字符串把加密与比对拖慢」。
const (
	MinPasswordLength = 8
	MaxPasswordLength = 128
)

// ValidateNewPassword 校验新密码是否可用。
//
// **刻意不做复杂度组合要求**：本仓的密码镜像并不是唯一凭据（学校认证是主路径），
// 强制组合规则只会让用户改用更可预测的写法。长度才是主要成本来源。
func ValidateNewPassword(pw string) error {
	if pw == "" {
		return identity.NewError(identity.CodeUnauthorized, "新密码不能为空")
	}
	// 先按原始字节数判上限，再判长度下限：中文等宽字符在 []rune 下计数更符合
	// 用户直觉，但上限必须按字节算，否则一个 128 个汉字的密码会占 384 字节。
	if len(pw) > MaxPasswordLength*4 {
		return identity.NewError(identity.CodeUnauthorized, "新密码过长")
	}
	if len([]rune(strings.TrimSpace(pw))) < MinPasswordLength {
		return identity.NewError(identity.CodeUnauthorized, "新密码至少 8 位")
	}
	if strings.ContainsAny(pw, "\r\n\t") {
		return identity.NewError(identity.CodeUnauthorized, "新密码不能包含换行或制表符")
	}
	return nil
}

// ValidateEmailAddress 是绑定邮箱前的格式校验。
//
// 与 flow 包里的 validateEmail 同一口径（长度、必须只有一个 @、域名含点），
// 但**必须在本包也有一份**：绑定流程走的是 login 子域，而 flow 的校验器
// 未被导出，为了不复述依赖方向（login 不该 import flow）在这里独立实现。
func ValidateEmailAddress(email string) error {
	if email == "" {
		return identity.NewError(identity.CodeUnauthorized, "邮箱不能为空")
	}
	if len(email) > 254 {
		return identity.NewError(identity.CodeUnauthorized, "邮箱过长")
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return identity.NewError(identity.CodeUnauthorized, "邮箱格式不正确")
	}
	if strings.Contains(email[at+1:], "@") {
		return identity.NewError(identity.CodeUnauthorized, "邮箱格式不正确")
	}
	domain := email[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return identity.NewError(identity.CodeUnauthorized, "邮箱格式不正确")
	}
	// 连续点（a@b..com）：上面三条都不拦得住，而它一定投递不到。
	if strings.Contains(domain, "..") {
		return identity.NewError(identity.CodeUnauthorized, "邮箱格式不正确")
	}
	if strings.ContainsAny(email, " \r\n\t") {
		return identity.NewError(identity.CodeUnauthorized, "邮箱不能包含空白字符")
	}
	return nil
}
