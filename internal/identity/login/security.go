package login

// 本文件是「账号安全类」操作：改密码、发送绑定邮箱验证码。
//
// 与登录的区别：登录回答「你是谁」，这里回答「证明你是本人之后，改掉你账号上的东西」。
// 共同点是都必须做凭据校验，所以放在同一子域，复用 passwordBox / mailCodes /
// loginFailures 三样基础设施，而不是另起一套（另起会导致两套冷却与两套加密口径）。

import (
	"context"
	"strings"

	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/mail"
)

// ChangePassword 修改农屿账密（password 方式）。
//
// 三个刻意的判定：
//  1. **必须先验证旧密码**。已有会话不等于能改密：会话可能是别人递来的设备上
//     还没退出的，改密这类操作必须本人当场证明知道当前密码。
//  2. **尚未设置过密码时，oldPassword 可以为空**。用户首次登录只走过学校认证时，
//     密码镜像可能不存在；这种情况下改密实际上是「首次设置」，不允许强制他
//     先想一个不存在的旧密码。
//  3. **不在本方法里吊销会话**。改密后清场由编排层调 session.RevokeAll 一起做——
//     本方法不 import session，保持「login 只回答你是谁」的依赖方向。
//
// 返回 (wasFirstSet, error)：wasFirstSet 供编排层决定文案（「已设置」还是「已修改」）。
func (s *Service) ChangePassword(ctx context.Context, userID int64, oldPassword, newPassword string) (bool, error) {
	if userID <= 0 {
		return false, identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	newPassword = strings.TrimSpace(newPassword)
	if err := ValidateNewPassword(newPassword); err != nil {
		return false, err
	}
	if s.passwordBox == nil {
		return false, identity.NewError(identity.CodeInternal, "密码加密能力未配置")
	}

	u, err := s.users.ByID(ctx, userID)
	if platform.IsNotFound(err) {
		return false, identity.NewError(identity.CodeUnauthorized, "用户不存在")
	}
	if err != nil {
		return false, identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}
	if u.Status != platform.UserActive {
		return false, identity.NewError(identity.CodeUserDisabled, "账号已被禁用")
	}

	// 按账号做失败计数：改密端点同样能被用来试探密码，不设冷却就是给了一个
	// 与登录同等威力、却没有同等防护的爆破入口。
	if s.loginFailures.Locked(ctx, ScopePassword, u.StudentNo) {
		return false, identity.NewError(identity.CodeTooManyAttempts, "尝试过多，请稍后再试")
	}

	m, err := s.methods.ByUserAndKind(ctx, u.ID, platform.LoginPassword)
	hasSecret := err == nil && len(m.SecretSealed) > 0
	if err != nil && !platform.IsNotFound(err) {
		return false, identity.WrapError(identity.CodeInternal, "查询登录方式失败", err)
	}

	isFirstSet := !hasSecret
	if !isFirstSet {
		plain, oerr := s.passwordBox.Open(m.SecretSealed)
		if oerr != nil {
			return false, identity.WrapError(identity.CodeInternal, "解密密码失败", oerr)
		}
		if !constantTimeEqual(string(plain), oldPassword) {
			s.loginFailures.Fail(ctx, ScopePassword, u.StudentNo)
			return false, identity.NewError(identity.CodeBadCredentials, "当前密码错误")
		}
	}

	if err := s.SetPassword(ctx, userID, newPassword); err != nil {
		return false, err
	}
	s.loginFailures.Reset(ScopePassword, u.StudentNo)
	return isFirstSet, nil
}

// SetPassword 直接把明文密码加密写入 password 登录方式（不校验旧密码）。
//
// 供 ChangePassword 与「密码重置」类流程复用。**调用方必须自己完成身份校验**：
// 本方法不做任何凭据判定。
func (s *Service) SetPassword(ctx context.Context, userID int64, plain string) error {
	if s.passwordBox == nil {
		return identity.NewError(identity.CodeInternal, "密码加密能力未配置")
	}
	sealed, err := s.passwordBox.Seal([]byte(plain))
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "加密密码失败", err)
	}
	// 已有 password 记录就更新密文；没有就绑一条。UpdateSecret 对不存在的行
	// 是静默成功的（UPDATE 影响 0 行），所以必须先查一次再决定走哪条。
	if _, err := s.methods.ByUserAndKind(ctx, userID, platform.LoginPassword); err == nil {
		if err := s.methods.UpdateSecret(ctx, userID, platform.LoginPassword, sealed); err != nil {
			return identity.WrapError(identity.CodeInternal, "写入密码失败", err)
		}
		return nil
	} else if !platform.IsNotFound(err) {
		return identity.WrapError(identity.CodeInternal, "查询登录方式失败", err)
	}

	u, err := s.users.ByID(ctx, userID)
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}
	if _, err := s.methods.Bind(ctx, platform.LoginMethod{
		UserID:       userID,
		Kind:         platform.LoginPassword,
		Identifier:   u.StudentNo,
		SecretSealed: sealed,
	}); err != nil {
		return identity.WrapError(identity.CodeInternal, "绑定密码登录方式失败", err)
	}
	return nil
}

// VerifyPasswordOnly 只校验「该用户的密码镜像是否等于 password」，**不判账号状态**。
//
// 给「解冻账号」用：解冻时账号正处在被禁用状态，LoginByPassword 会在状态判断处
// 直接拒绝，那条路径走不到密码比对。这里把「校验密码」单独抽出来，
// 由调用方决定拿到结果之后做什么。
//
// 失败计数照常记录：这个方法同样可被用来爆破密码，不能因为它的调用方
// 是「解冻」就放松防护。错误消息统一，不区分「没有设置密码」与「密码错误」。
func (s *Service) VerifyPasswordOnly(ctx context.Context, userID int64, password string) error {
	if s.passwordBox == nil {
		return identity.NewError(identity.CodeInternal, "密码加密能力未配置")
	}
	u, err := s.users.ByID(ctx, userID)
	if err != nil {
		return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
	}
	if s.loginFailures.Locked(ctx, ScopePassword, u.StudentNo) {
		return identity.NewError(identity.CodeTooManyAttempts, "尝试过多，请稍后再试")
	}
	m, err := s.methods.ByUserAndKind(ctx, userID, platform.LoginPassword)
	if err != nil || len(m.SecretSealed) == 0 {
		s.loginFailures.Fail(ctx, ScopePassword, u.StudentNo)
		return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
	}
	plain, oerr := s.passwordBox.Open(m.SecretSealed)
	if oerr != nil {
		return identity.WrapError(identity.CodeInternal, "解密密码失败", oerr)
	}
	if !constantTimeEqual(string(plain), password) {
		s.loginFailures.Fail(ctx, ScopePassword, u.StudentNo)
		return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
	}
	s.loginFailures.Reset(ScopePassword, u.StudentNo)
	return nil
}

// SendBindMailCode 给「当前用户」新邮箱发验证码（绑定/换绑邮箱用）。
//
// 与 SendMailCode（登录用）的关键差别：那边按 email 反查是否已绑定账号，
// 未绑定就直接拒绝；这边要绑的本就是**尚未绑定**的邮箱，所以不能复用。
//
// 但必须保留一条比登录更严的检查：**该邮箱已被别的账号占用时立即拒绝**，
// 否则用户会输入验证码之后才在最后一步失败，白等一封邮件。
func (s *Service) SendBindMailCode(ctx context.Context, email string) error {
	email = normalizeEmail(email)
	if err := ValidateEmailAddress(email); err != nil {
		return err
	}
	if s.mailCodes == nil || s.mailer == nil {
		return identity.NewError(identity.CodeInternal, "邮件投递能力未配置")
	}

	if _, err := s.methods.ByIdentifier(ctx, platform.LoginMailCode, email); err == nil {
		return identity.NewError(identity.CodeConflict, "该邮箱已绑定其他账号")
	} else if !platform.IsNotFound(err) {
		return identity.WrapError(identity.CodeInternal, "查询邮箱绑定情况失败", err)
	}

	// 冷却与登录验证码共用同一份 Redis 键：同一个邮箱两种用途不该各有各的
	// 冷却窗口，否则用户能在两条路径间来回发信绕过。
	if remain, err := s.mailCodes.Cooldown(ctx, email); err == nil && remain > 0 {
		return identity.NewError(identity.CodeTooManyAttempts, "验证码仍在有效期内，请稍后再试")
	}

	code, err := mail.GenerateMailCode(6)
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "生成验证码失败", err)
	}
	if err := s.mailCodes.Issue(ctx, email, code, mailCodeTTL); err != nil {
		if mail.IsCooldown(err) {
			return identity.NewError(identity.CodeTooManyAttempts, "验证码仍在有效期内，请稍后再试")
		}
		return identity.WrapError(identity.CodeInternal, "写入验证码失败", err)
	}
	if err := s.mailer.SendMailCode(ctx, email, code); err != nil {
		// 投递失败就作废，避免「用户没收到但已进入冷却期」。
		_ = s.mailCodes.Clear(ctx, email)
		return identity.WrapError(identity.CodeInternal, "发送验证码失败", err)
	}
	return nil
}

// VerifyMailCode 校验并消费一次邮箱验证码。绑定流程的最后一步用它。
func (s *Service) VerifyMailCode(ctx context.Context, email, code string) error {
	if s.mailCodes == nil {
		return identity.NewError(identity.CodeInternal, "邮件能力未配置")
	}
	ok, err := s.mailCodes.Verify(ctx, normalizeEmail(email), strings.TrimSpace(code))
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "校验验证码失败", err)
	}
	if !ok {
		return identity.NewError(identity.CodeBadCredentials, "验证码错误或已过期")
	}
	return nil
}
