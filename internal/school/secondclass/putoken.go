package secondclass

import (
	"context"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"net/http"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school"
	"strings"
	"time"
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

	base := make([]RecipeHeader, 0, len(r.Headers)+1)
	for _, h := range r.Headers {
		if h.Name == PUAuthHeaderName {
			continue
		}
		base = append(base, h)
	}
	out.Headers = append(base, RecipeHeader{Name: PUAuthHeaderName, Value: tok})
	if out.Auth.Name == PUAuthHeaderName {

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

// RegisterPUToken 挂载 PU token 托管路由。
//
// 与 Register（缓存）分开：托管需要额外注入 token 存储，
// 没配存储时不该注册这组路由（否则客户端拿到 503 而不是 404，
// 会误以为「功能坏了」而不是「这个部署没启用」）。
func RegisterPUToken(r gin.IRouter, svc *Service) {
	r.POST("/school/secondclass-session", submitPUTokenHandler(svc))
	r.GET("/school/secondclass-session", statusPUTokenHandler(svc))
	r.DELETE("/school/secondclass-session", clearPUTokenHandler(svc))
}

// putokenSubmitRequest 是提交 token 的请求体。
//
// 只收 token 一个字段：身份永远来自认证中间件（requireUserID），
// 绝不接受请求体里的 userID——否则任何人都能给别人的账户写 token。
type putokenSubmitRequest struct {
	Token string `json:"token"`
}

func submitPUTokenHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		var in putokenSubmitRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: "bad_request", Message: "请求体非法",
			})
			return
		}
		exp, err := svc.SubmitPUToken(c.Request.Context(), userID, in.Token)
		if err != nil {
			writePUTokenError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"present":   true,
			"expiresAt": exp.UTC().Format("2006-01-02T15:04:05Z07:00"),
		})
	}
}

func statusPUTokenHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		st := svc.PUTokenStatusOf(c.Request.Context(), userID)
		resp := gin.H{"present": st.Present}
		if st.Present {
			resp["expiresAt"] = st.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		c.JSON(http.StatusOK, resp)
	}
}

func clearPUTokenHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		if err := svc.ClearPUToken(c.Request.Context(), userID); err != nil {
			writePUTokenError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"cleared": true})
	}
}

// writePUTokenError 把托管相关错误映射成客户端可行动的响应。
func writePUTokenError(c *gin.Context, err error) {
	if errors.Is(err, ErrPUTokenStoreUnavailable) {

		c.JSON(http.StatusServiceUnavailable, errorResponse{
			Code: "cache_unavailable", Message: "PU token 托管未启用",
		})
		return
	}
	// 会话失效单独给 401，客户端据此重新登录。
	var se *school.Error
	if errors.As(err, &se) && se.Code == school.CodeSessionExpired {
		c.JSON(http.StatusUnauthorized, errorResponse{
			Code: "unauthorized", Message: "缺少已认证身份",
		})
		return
	}

	c.JSON(http.StatusBadRequest, errorResponse{
		Code: "bad_request", Message: err.Error(),
	})
}
