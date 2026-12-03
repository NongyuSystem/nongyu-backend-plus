package flow

// 本文件是「账号自助管理」的 HTTP 传输层，与 handler.go 同一分工：
// 只做「翻译请求 → 调编排 → 写响应」，不做业务判断。
//
// 端点（都需要有效 App 会话；身份只从 context 取）：
//   GET    /identity/devices                 登录设备列表
//   DELETE /identity/devices/:sessionId      踢掉指定设备
//   DELETE /identity/devices                 踢掉其他所有设备
//   POST   /identity/email/bind/code         给待绑定邮箱发验证码
//   POST   /identity/email/bind              校验验证码并绑定
//   POST   /identity/password/change         修改密码
//   POST   /identity/freeze                  冻结账号
//   POST   /identity/unfreeze                解冻账号
//   DELETE /identity/me                      注销账号
//
// 冻结必须在**未认证的会话之外**也能解冻：账号冻结后所有会话被吊销，
// 用户拿不到令牌，如果不提供一条凭据式的解冻路径，「冻结」就成了不可逆的注销。
// 所以 /identity/unfreeze 接受「学号 + 密码」在请求体里，而不是要求会话。

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/server"
)

// RegisterAccount 挂载账号自助管理路由。
func RegisterAccount(r gin.IRouter, svc *Service) {
	r.GET("/identity/devices", listDevicesHandler(svc, server.CurrentUserID, server.CurrentSessionID))
	r.DELETE("/identity/devices", kickOtherDevicesHandler(svc, server.CurrentUserID, server.CurrentSessionID))
	r.DELETE("/identity/devices/:sessionId", kickDeviceHandler(svc, server.CurrentUserID, server.CurrentSessionID))
	r.POST("/identity/email/bind/code", sendBindMailCodeHandler(svc))
	r.POST("/identity/email/bind", bindEmailHandler(svc, server.CurrentUserID))
	r.POST("/identity/password/change", changePasswordHandler(svc, server.CurrentUserID, server.CurrentSessionID))
	r.POST("/identity/freeze", freezeHandler(svc, server.CurrentUserID))
	r.POST("/identity/unfreeze", unfreezeHandler(svc))
	r.DELETE("/identity/me", cancelAccountHandler(svc, server.CurrentUserID))
}

// requireUser 取当前用户；取不到直接写 401 并返回 false。
func requireUser(c *gin.Context, userID func(*gin.Context) (int64, bool)) (int64, bool) {
	uid, ok := userID(c)
	if !ok || uid <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"code": string(identity.CodeUnauthorized)})
		return 0, false
	}
	return uid, true
}

// ── 登录设备 ────────────────────────────────────────────────────

func listDevicesHandler(svc *Service, userID func(*gin.Context) (int64, bool), sid func(*gin.Context) (string, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		cur, _ := sid(c)
		items, err := svc.Devices(c.Request.Context(), uid, cur)
		if err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func kickDeviceHandler(svc *Service, userID func(*gin.Context) (int64, bool), sid func(*gin.Context) (string, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		cur, _ := sid(c)
		n, err := svc.KickDevice(c.Request.Context(), uid, c.Param("sessionId"), cur)
		if err != nil {
			writeIdentityError(c, err)
			return
		}
		// n=0 表示该会话不属于本人或已失效。刻意不回 404：
		// 区分「不存在」与「不是你的」会让这个端点变成探测别人会话 id 的工具。
		c.JSON(http.StatusOK, gin.H{"ok": true, "revoked": n})
	}
}

func kickOtherDevicesHandler(svc *Service, userID func(*gin.Context) (int64, bool), sid func(*gin.Context) (string, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		cur, _ := sid(c)
		n, err := svc.KickOtherDevices(c.Request.Context(), uid, cur)
		if err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "revoked": n})
	}
}

// ── 绑定邮箱 ────────────────────────────────────────────────────

func sendBindMailCodeHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Email string `json:"email"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
			return
		}
		if err := svc.SendBindMailCode(c.Request.Context(), req.Email); err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"sent": true})
	}
}

func bindEmailHandler(svc *Service, userID func(*gin.Context) (int64, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		var req struct {
			Email string `json:"email"`
			Code  string `json:"code"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
			return
		}
		if err := svc.BindEmail(c.Request.Context(), uid, req.Email, req.Code); err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "email": req.Email})
	}
}

// ── 修改密码 ────────────────────────────────────────────────────

func changePasswordHandler(svc *Service, userID func(*gin.Context) (int64, bool), sid func(*gin.Context) (string, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		var req struct {
			OldPassword string `json:"oldPassword"`
			NewPassword string `json:"newPassword"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
			return
		}
		cur, _ := sid(c)
		firstSet, revoked, err := svc.ChangePassword(c.Request.Context(), uid, req.OldPassword, req.NewPassword, cur)
		if err != nil {
			writeIdentityError(c, err)
			return
		}
		// firstSet=true 表示这是首次设置密码（此前只有学校认证），客户端据此换文案。
		c.JSON(http.StatusOK, gin.H{"ok": true, "firstSet": firstSet, "revokedOtherSessions": revoked})
	}
}

// ── 冻结 / 解冻 ─────────────────────────────────────────────────

func freezeHandler(svc *Service, userID func(*gin.Context) (int64, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		if err := svc.Freeze(c.Request.Context(), uid); err != nil {
			writeIdentityError(c, err)
			return
		}
		// 冻结后当前令牌已随会话一起吊销，客户端应立刻回到登录页。
		c.JSON(http.StatusOK, gin.H{"ok": true, "signedOut": true})
	}
}

// unfreezeHandler 用「学号 + 密码」解冻。
//
// 不接受会话：冻结会吊销全部会话，此时用户手上没有可用令牌。
// 凭据校验复用 login 的密码登录路径（含失败锁定），而不是另写一套比对。
func unfreezeHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			StudentNo string `json:"studentNo"`
			Password  string `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request"})
			return
		}
		if err := svc.UnfreezeWithCredentials(c.Request.Context(), req.StudentNo, req.Password); err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ── 注销 ────────────────────────────────────────────────────────

func cancelAccountHandler(svc *Service, userID func(*gin.Context) (int64, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userID)
		if !ok {
			return
		}
		if err := svc.CancelAccount(c.Request.Context(), uid); err != nil {
			writeIdentityError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "signedOut": true})
	}
}
