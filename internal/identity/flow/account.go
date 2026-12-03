package flow

// 本文件是「账号自助管理」的编排：登录设备、绑定邮箱、改密码、冻结、注销。
//
// 它们都属于「对已认证本人的账号操作」，所以统一放在编排层：
// 每一步都要跨 login（验凭据）、session（清场）、user（写画像）、users（改状态），
// 放进任何一个子域都会逼那个子域反向依赖另外两个。
//
// 一条贯穿全部方法的规矩：**身份只从 context 取，绝不接受请求体里的 userID**。
// 这条规矩是为了堵住「拿别人的 id 把别人冻结/注销」这类越权（与 logout/all 同一口径）。

import (
	"context"
	"strconv"
	"strings"

	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/platform"
)

// ── 登录设备 ────────────────────────────────────────────────────

// Devices 返回当前用户的 App 会话设备列表（当前设备排最前）。
func (s *Service) Devices(ctx context.Context, userID int64, currentSessionID string) ([]DeviceView, error) {
	if userID <= 0 {
		return nil, identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	rows, err := s.sessions.Devices(ctx, userID, platform.ScopeApp, currentSessionID)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceView, 0, len(rows))
	for _, d := range rows {
		out = append(out, DeviceView{
			SessionID: d.SessionID,
			DeviceID:  d.DeviceID,
			CreatedAt: d.CreatedAt.Unix(),
			ExpiresAt: d.ExpiresAt.Unix(),
			Current:   d.Current,
		})
	}
	return out, nil
}

// DeviceView 是登录设备列表的一项（时间用 Unix 秒，避免时区歧义）。
type DeviceView struct {
	SessionID string `json:"sessionId"`
	// DeviceID 是客户端登录时上报的设备标识；可能为空串（老版本客户端没传）。
	DeviceID  string `json:"deviceId"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
	Current   bool   `json:"current"`
}

// KickDevice 踢掉指定会话；踢自己的会被拒（应走登出）。
func (s *Service) KickDevice(ctx context.Context, userID int64, sessionID, currentSessionID string) (int, error) {
	if userID <= 0 {
		return 0, identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	return s.sessions.KickSession(ctx, userID, platform.ScopeApp, sessionID, currentSessionID)
}

// KickOtherDevices 踢掉除当前设备外的全部会话。
func (s *Service) KickOtherDevices(ctx context.Context, userID int64, currentSessionID string) (int, error) {
	if userID <= 0 {
		return 0, identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	return s.sessions.KickOther(ctx, userID, platform.ScopeApp, currentSessionID)
}

// ── 绑定 / 换绑邮箱 ─────────────────────────────────────────────

// SendBindMailCode 给待绑定邮箱发验证码。
func (s *Service) SendBindMailCode(ctx context.Context, email string) error {
	return s.login.SendBindMailCode(ctx, email)
}

// BindEmail 校验验证码后把邮箱绑定为 mailcode 登录方式，并写回画像。
//
// 换绑时要把旧的 mailcode 登录方式解绑：login_methods 有 (user_id, kind) 唯一约束，
// 不解绑就会在 Bind 时报唯一冲突，用户看到的是「绑定失败」而不是「已换成新邮箱」。
func (s *Service) BindEmail(ctx context.Context, userID int64, email, code string) error {
	if userID <= 0 {
		return identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if err := s.login.VerifyMailCode(ctx, email, code); err != nil {
		return err
	}

	if _, err := s.methods.ByIdentifier(ctx, platform.LoginMailCode, email); err == nil {
		return identity.NewError(identity.CodeConflict, "该邮箱已绑定其他账号")
	} else if !platform.IsNotFound(err) {
		return identity.WrapError(identity.CodeInternal, "查询邮箱绑定情况失败", err)
	}

	// 先解绑旧的（如果有），再绑新的。顺序不能反：反了会撞 (user_id, kind) 唯一约束。
	if err := s.methods.Unbind(ctx, userID, platform.LoginMailCode); err != nil && !platform.IsNotFound(err) {
		return identity.WrapError(identity.CodeInternal, "解绑旧邮箱失败", err)
	}
	if _, err := s.methods.Bind(ctx, platform.LoginMethod{
		UserID:     userID,
		Kind:       platform.LoginMailCode,
		Identifier: email,
	}); err != nil {
		return identity.WrapError(identity.CodeInternal, "绑定邮箱失败", err)
	}

	// 画像里的 email 字段是「展示用」，与登录方式分开存：登录方式决定能不能用这个邮箱
	// 登录，画像决定界面上显示什么。两者必须一起写，否则会出现「登录里能选这个邮箱，
	// 界面上还是旧邮箱」。
	if err := s.users.UpdateEmail(ctx, userID, email); err != nil {
		return err
	}
	return nil
}

// ── 修改密码 ────────────────────────────────────────────────────

// ChangePassword 改密，成功后吊销**除当前会话外**的其他会话。
//
// 为什么保留当前会话：改密后立刻把用户踢下线，等于让他在自己的手机上要重登一次；
// 而改密的真实意图通常是「把别处的登录清掉」。当前设备是用户自己正在用的，保留。
func (s *Service) ChangePassword(ctx context.Context, userID int64, oldPassword, newPassword, currentSessionID string) (wasFirstSet bool, revoked int, err error) {
	if userID <= 0 {
		return false, 0, identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	wasFirstSet, err = s.login.ChangePassword(ctx, userID, oldPassword, newPassword)
	if err != nil {
		return false, 0, err
	}
	n, kerr := s.sessions.KickOther(ctx, userID, platform.ScopeApp, currentSessionID)
	if kerr != nil {
		// 改密已经成功，清场失败不回滚密码（回滚反而让用户困惑）。
		// 记日志由调用方决定；这里把错误忽略但保证密码已生效。
		return wasFirstSet, 0, nil
	}
	return wasFirstSet, n, nil
}

// ── 冻结 / 解冻 ─────────────────────────────────────────────────

// Freeze 冻结账号：置为 disabled 并踢掉全部 App 会话。
//
// 为什么复用 disabled 状态而不是加一个「frozen」状态：本仓的鉴权链只在
// 「状态 == active」时放行，加第二个非活跃状态需要同时改鉴权、登录、管理台
// 三处判定，收益只是一个界面文案的差别。冻结与禁用在效果上本就相同
// （不能登录、已登录的立刻失效），区别在于「谁操作的」——那属于审计范畴。
func (s *Service) Freeze(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	if s.userRepo == nil {
		return identity.NewError(identity.CodeInternal, "用户仓储未配置")
	}
	if err := s.userRepo.SetStatus(ctx, userID, platform.UserDisabled); err != nil {
		return identity.WrapError(identity.CodeInternal, "冻结账号失败", err)
	}
	if _, err := s.sessions.RevokeAll(ctx, userID, platform.ScopeApp); err != nil {
		return err
	}
	return nil
}

// Unfreeze 解冻账号：恢复为 active。
//
// **不重新签发会话**：解冻只恢复「以后能登录」，原来的令牌已经吊销，
// 用户需要重新登录一次。这样做是为了不留一个「解冻后旧令牌突然又能用」的窗口。
func (s *Service) Unfreeze(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	if s.userRepo == nil {
		return identity.NewError(identity.CodeInternal, "用户仓储未配置")
	}
	u, err := s.userRepo.ByID(ctx, userID)
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}
	if u.Status == platform.UserActive {
		return nil // 幂等
	}
	if err := s.userRepo.SetStatus(ctx, userID, platform.UserActive); err != nil {
		return identity.WrapError(identity.CodeInternal, "解冻账号失败", err)
	}
	return nil
}

// UnfreezeWithCredentials 用「学号 + 密码」解冻。
//
// 这里必须**绕过** LoginByPassword 的「账号被禁用就拒绝」判定——那是登录该有的
// 行为，而解冻的场景恰恰是账号正处在被禁用状态。做法是把凭据校验单独拿来用：
// 未冻结时，LoginByPassword 的失败就会在「禁用」这一步之前发生，
// 所以反过来先查状态、再校验密码。
//
// 安全口令：**不给「学号是否存在」可探测的信号**。无论账号存不存在、
// 密码对不对，失败一律返回同一个 bad_credentials。
func (s *Service) UnfreezeWithCredentials(ctx context.Context, studentNo, password string) error {
	studentNo = strings.TrimSpace(studentNo)
	if studentNo == "" || password == "" {
		return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
	}
	if s.userRepo == nil {
		return identity.NewError(identity.CodeInternal, "用户仓储未配置")
	}

	u, err := s.userRepo.ByStudentNo(ctx, studentNo)
	if err != nil {
		// 不存在与查库错误对外同一形状：不暴露账号是否存在。
		return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
	}
	if u.Status == platform.UserActive {
		// 已经是正常状态：幂等返回成功。但**仍需校验密码**，否则这个端点
		// 会变成「给任意学号发一个请求就能确认该账号存在且未被冻结」的探测口。
		if _, verr := s.login.LoginByPassword(ctx, studentNo, password); verr != nil {
			return identity.NewError(identity.CodeBadCredentials, "学号或密码错误")
		}
		return nil
	}

	// 账号处于禁用态：LoginByPassword 会因为状态判断直接拒绝，所以这里直接校验密码密文。
	if err := s.login.VerifyPasswordOnly(ctx, u.ID, password); err != nil {
		return err
	}
	if err := s.userRepo.SetStatus(ctx, u.ID, platform.UserActive); err != nil {
		return identity.WrapError(identity.CodeInternal, "解冻账号失败", err)
	}
	return nil
}

// ── 注销 ────────────────────────────────────────────────────────

// CancelAccount 注销账号：擦除个人信息、解绑全部登录方式、吊销全部会话，最后置为禁用。
//
// **这是软注销，不是删行**。三条理由：
//  1. users 被 sessions / login_methods / 帖子 / 消息 等多处以 ON DELETE CASCADE
//     或外键引用，直接 DELETE 会连带删掉别人的帖子回复与消息记录；
//  2. 学校学号是唯一身份，删行后同一个人再登录会被当成新用户重新建号，
//     "注销"实际上没有起到任何作用；
//  3. 审计与合规要求保留「这个账号存在过」的事实。
//
// 因此采取的是：清空画像里的**个人信息**、解绑全部登录方式、吊销全部会话、
// 状态置 disabled。下次以学校认证重新登录时，会走 Ensure 建一个**新**账号，
// 而旧账号下的内容仍以旧 id 归属，不会被新账号继承。
func (s *Service) CancelAccount(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return identity.NewError(identity.CodeUnauthorized, "缺少已认证身份")
	}
	if s.userRepo == nil || s.users == nil {
		return identity.NewError(identity.CodeInternal, "用户仓储未配置")
	}

	u, err := s.userRepo.ByID(ctx, userID)
	if err != nil {
		return identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}

	// 1) 擦个人信息（保留行与学号，只清可识别个人的字段）。
	if err := s.users.ErasePersonalInfo(ctx, userID); err != nil {
		return err
	}
	// 2) 解绑全部登录方式，让这个账号再也登不进来。
	for _, kind := range []platform.LoginMethodKind{
		platform.LoginSchool, platform.LoginPassword, platform.LoginMailCode, platform.LoginIDCard,
	} {
		if err := s.methods.Unbind(ctx, userID, kind); err != nil && !platform.IsNotFound(err) {
			return identity.WrapError(identity.CodeInternal, "解绑登录方式失败", err)
		}
	}
	// 3) 吊销全部会话。
	if _, err := s.sessions.RevokeAll(ctx, userID, platform.ScopeApp); err != nil {
		return err
	}
	if _, err := s.sessions.RevokeAll(ctx, userID, platform.ScopeAdmin); err != nil {
		return err
	}
	// 4) 置为禁用（最后一步：前面任何一步失败，账号仍可用，用户可重试）。
	if err := s.userRepo.SetStatus(ctx, userID, platform.UserDisabled); err != nil {
		return identity.WrapError(identity.CodeInternal, "注销账号失败", err)
	}

	// 5) 清掉保管的学校凭据：注销后还留着 tgt 是明显的越权面。
	if s.credentialCleaner != nil {
		_ = s.credentialCleaner.ClearCredential(ctx, strconv.FormatInt(u.ID, 10))
	}
	return nil
}
