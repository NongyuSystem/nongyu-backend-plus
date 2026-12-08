package secondclass

// i川农（PU）token 托管的 HTTP 层。
//
//
//	POST   /school/secondclass-session   客户端交上 i川农 WebView 里的 x-access-token
//	GET    /school/secondclass-session   查询是否已保管（永不回显 token 值）
//	DELETE /school/secondclass-session   清掉（登出或客户端发现失效时）
//
// 与 jiaowu 域的 /school/webvpn-session 完全同构——同一个安全边界：
// 凭据只进不出，查询端点只回 present/expiresAt。

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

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
		// 与 webvpn 的 cache_unavailable 同码：都是「这个部署没启用该能力」。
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
	// 形态不合法等校验错误：400 而不是 500（是调用方传错了值）。
	c.JSON(http.StatusBadRequest, errorResponse{
		Code: "bad_request", Message: err.Error(),
	})
}
