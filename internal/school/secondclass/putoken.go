package secondclass

// i川农（PU）平台的 x-access-token 托管。
//
// 为什么需要它：二课平台 jk.sicau.edu.cn 的接口要 `x-access-token` 头，
// 而这个 token 只能由客户端在 i川农 WebView 里登录后拿到。托管到后端后，
// 后端可以代客户端取二课数据，客户端本地不落 token。
//
// ⚠️ 这**改变了本包的原始定位**：包注释原本写着「二课后端零出站、零凭据，
// x-access-token 由客户端持有，后端从不接收」。托管的理由与 WebVPN 票完全一致
// （客户端拿不到跨域 cookie，只能交给后端代跑），因此这里的做法刻意与
// jiaowu 域的 webvpn.go 同构：
//
//   - token 只进不出：POST 存入（加密），GET 只回 present/expiresAt；
//   - 身份只来自认证中间件，请求体绝不接受 userID；
//   - 审计只记结果，绝不记 token 值。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school"
)

const (
	// PUTokenTTL 是托管 token 的保管时长。
	//
	// 取 7 天：二课平台的 token 有效期由它自己决定（实测数周），
	// 但我们不能假设无限有效——存太久会拿着死 token 反复失败。
	// 过期后客户端重新登录 i川农并重交即可。
	PUTokenTTL = 7 * 24 * time.Hour

	// puTokenMaxLen 是 token 长度上限，防止用超长串打爆存储。
	puTokenMaxLen = 4096
)

// ErrPUTokenStoreUnavailable 表示没配 token 存储（未启用托管）。
var ErrPUTokenStoreUnavailable = errors.New("secondclass: PU token 托管未启用")

// PUTokenStore 保管加密后的 PU token。
//
// 与 platform.TicketStore 的分工：那个存的是裸密文 + 过期时刻，
// 本接口多一层「形态校验后的封装」，由装配层的桥实现。
type PUTokenStore interface {
	// Put 写入 token（调用方保证已加密），expiresAt 为零值表示无明确过期。
	Put(ctx context.Context, userID string, token string, expiresAt time.Time) error
	// Get 读取 token；不存在返回 school 侧的缺失错误语义（这里用是 Err 判断）。
	Get(ctx context.Context, userID string) (token string, expiresAt time.Time, err error)
	Delete(ctx context.Context, userID string) error
}

// BindPUTokenStore 注入 token 存储（与 jiaowu.BindWebVPNTicketStore 同形）。
func (s *Service) BindPUTokenStore(store PUTokenStore) { s.puTokens = store }

// LooksLikePUToken 判断 token 形态是否合理。
//
// 只做形态校验、**不校验有效性**——有效性只有二课平台知道，
// 任何本地判断都会误判。真正失效发生在第一次代取时（401/403 即判定失效）。
func LooksLikePUToken(tok string) bool {
	if len(tok) == 0 || len(tok) > puTokenMaxLen {
		return false
	}
	for _, r := range tok {
		// 可见 ASCII：拒绝空白与控制字符（防止头部注入）。
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return strings.TrimSpace(tok) == tok
}

// SubmitPUToken 接收客户端在 i川农 WebView 登录后拿到的 x-access-token。
//
// 返回过期时刻；失败原因由调用方映射成 HTTP（见 handler）。
func (s *Service) SubmitPUToken(ctx context.Context, userID, token string) (time.Time, error) {
	if strings.TrimSpace(userID) == "" {
		return time.Time{}, &school.Error{Code: school.CodeSessionExpired}
	}
	token = strings.TrimSpace(token)
	if !LooksLikePUToken(token) {
		s.auditPUToken(ctx, userID, "shape_rejected")
		return time.Time{}, fmt.Errorf("secondclass: PU token 形态不合法（应为 1..%d 位可见 ASCII 且不含空白）", puTokenMaxLen)
	}
	if s.puTokens == nil {
		return time.Time{}, ErrPUTokenStoreUnavailable
	}
	expiresAt := s.clock.Now().Add(PUTokenTTL)
	if err := s.puTokens.Put(ctx, userID, token, expiresAt); err != nil {
		return time.Time{}, fmt.Errorf("secondclass: 保管 PU token 失败：%w", err)
	}
	// 审计只记结果，绝不记 token 值。
	s.auditPUToken(ctx, userID, "stored")
	return expiresAt, nil
}

// PUTokenStatus 是「有没有保管」的只读结果，**不含 token 值**。
type PUTokenStatus struct {
	Present   bool
	ExpiresAt time.Time
}

// PUTokenStatusOf 查询某用户是否已托管 token。
func (s *Service) PUTokenStatusOf(ctx context.Context, userID string) PUTokenStatus {
	if s.puTokens == nil {
		return PUTokenStatus{}
	}
	_, exp, err := s.puTokens.Get(ctx, userID)
	if err != nil {
		return PUTokenStatus{}
	}
	// 已过期：视为不存在（但不清除，让调用方能区分「从没交过」与「过期了」？
	// 不——客户端只关心「现在能不能用」，过期即不可用，按不存在处理更实用）。
	if !exp.IsZero() && s.clock.Now().After(exp) {
		return PUTokenStatus{Present: false}
	}
	return PUTokenStatus{Present: true, ExpiresAt: exp}
}

// ClearPUToken 清掉托管的 token（登出或客户端发现失效时）。
func (s *Service) ClearPUToken(ctx context.Context, userID string) error {
	if s.puTokens == nil {
		return ErrPUTokenStoreUnavailable
	}
	if err := s.puTokens.Delete(ctx, userID); err != nil {
		return fmt.Errorf("secondclass: 清除 PU token 失败：%w", err)
	}
	s.auditPUToken(ctx, userID, "cleared")
	return nil
}

// PUToken 取出明文 token（仅供内部代取二课数据使用，**绝不出现在 HTTP 响应里**）。
func (s *Service) PUToken(ctx context.Context, userID string) (string, error) {
	if s.puTokens == nil {
		return "", ErrPUTokenStoreUnavailable
	}
	tok, exp, err := s.puTokens.Get(ctx, userID)
	if err != nil {
		return "", err
	}
	if !exp.IsZero() && s.clock.Now().After(exp) {
		return "", platform.ErrNotFound
	}
	return tok, nil
}

// PUAuthHeaderName 是二课平台要求的凭据头名（配方里 auth.name 的同源常量）。
const PUAuthHeaderName = "x-access-token"

// InjectPUToken 把已托管的 token 作为一条固定 header 注入配方。
//
// 为什么这样做（与课程表 / webvpn 同一形态，契约不变）：
//
//	jiaowu 的 cache_miss 下发 `cookies: [{name, value}]`，webvpn 在下发地址时
//	把网关票放进同形数组——**后端把凭据值直接交给客户端**是既有约定。
//	二课的凭据是 header 而不是 cookie，所以放进 `headers: [{name, value}]`，
//	用的仍是 RecipeHeader{Name, Value} 这个既有结构，**不新增任何字段**。
//
// 返回值 loaded 表示「这次真的填了 token」：
//   - 没托管 / 已过期：返回原配方、loaded=false，客户端可继续自己带 token
//     （配方里的 auth 仍写着 from=client，向后兼容）；
//   - 有 token：返回副本、loaded=true，忽略客户端自带的那一个。
//
// 注意：**不修改全局配方表**。配方是编译期共享的静态数据，直接改它会污染
// 所有用户的响应。这里复制一份再改。
func (s *Service) InjectPUToken(ctx context.Context, userID string, r Recipe) (Recipe, bool) {
	tok, err := s.PUToken(ctx, userID)
	if err != nil || tok == "" {
		return r, false
	}
	out := r
	// 拷贝切片，避免 append 改到底层数组（recipes 是包级共享变量）。
	base := make([]RecipeHeader, 0, len(r.Headers)+1)
	for _, h := range r.Headers {
		if h.Name == PUAuthHeaderName {
			continue // 已有同名的静态头就先摘掉，避免重复
		}
		base = append(base, h)
	}
	out.Headers = append(base, RecipeHeader{Name: PUAuthHeaderName, Value: tok})
	if out.Auth.Name == PUAuthHeaderName {
		// 凭据由后端提供，from 相应改成 server，让客户端知道不用自己带。
		out.Auth.From = "server"
	}
	return out, true
}

// auditPUToken 记一条审计（不记 token 值）。
//
// target 传字面量而不是 school.TargetName：那个类型是**出站白名单**
// （jiaowu/auth/webvpn 三个 host），二课是零出站域，不该混进去。
func (s *Service) auditPUToken(ctx context.Context, userID, result string) {
	s.audit(ctx, userID, "secondclass_pu_token", result, "secondclass")
}
