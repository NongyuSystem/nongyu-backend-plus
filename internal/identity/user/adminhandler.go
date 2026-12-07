package user

// 管理端用户管理的 HTTP 层。
//
// 路由（由装配层挂到 adminGroup：ScopeAdmin + AdminOnly(RoleAdmin)）：
//   GET   /admin/users              分页列表（关键字/角色/状态筛选）
//   PATCH /admin/users/:id/role     改角色
//   PATCH /admin/users/:id/status   启停
//   GET   /admin/users/:id          单用户详情（用户 + 画像）
//
// 身份与角色**只从会话上下文取**（server.CtxUserID / server.CtxRole），
// 绝不接受请求体里的 actorId / actorRole——否则任何 admin 都能伪造成 superuser。

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/server"
)

// RegisterUserAdmin 挂载管理端用户管理路由。
func RegisterUserAdmin(r gin.IRouter, svc *UserAdminService) {
	r.GET("/admin/users", adminListUsersHandler(svc))
	r.GET("/admin/users/:id", adminGetUserHandler(svc))
	r.PATCH("/admin/users/:id/role", adminSetRoleHandler(svc))
	r.PATCH("/admin/users/:id/status", adminSetStatusHandler(svc))
}

// requireActor 取当前操作者 (id, role)。
//
// 取不到直接 401/403：这是 fail-closed，绝不能拿零值继续往下走
// （零值 userID=0 在业务层虽会被拦，但在这里断掉能少一次无效查询）。
func requireActor(c *gin.Context) (int64, platform.Role, bool) {
	uid, ok := server.CurrentUserID(c)
	if !ok || uid <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
		return 0, 0, false
	}
	v, exists := c.Get(server.CtxRole)
	if !exists {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeForbidden, "缺少角色信息"))
		return 0, 0, false
	}
	roleI, ok := v.(int)
	if !ok {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeForbidden, "角色信息不合法"))
		return 0, 0, false
	}
	return uid, platform.Role(roleI), true
}

func parseUserID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "用户 id 必须是正整数"))
		return 0, false
	}
	return id, true
}

func adminListUsersHandler(svc *UserAdminService) gin.HandlerFunc {
	return func(c *gin.Context) {
		q := ListQuery{
			Keyword: c.Query("keyword"),
		}
		if raw := c.Query("afterId"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "afterId 不合法"))
				return
			}
			q.AfterID = v
		}
		if raw := c.Query("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v <= 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "limit 不合法"))
				return
			}
			q.Limit = v
		}
		if raw := c.Query("role"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 16)
			if err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "role 不合法"))
				return
			}
			r16 := int16(v)
			q.Role = &r16
		}
		if raw := c.Query("status"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 16)
			if err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "status 不合法"))
				return
			}
			s16 := int16(v)
			q.Status = &s16
		}

		res, err := svc.List(c.Request.Context(), q)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, res)
	}
}

func adminGetUserHandler(svc *UserAdminService) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseUserID(c)
		if !ok {
			return
		}
		u, err := svc.users.ByID(c.Request.Context(), id)
		if err != nil {
			if platform.IsNotFound(err) {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "用户不存在"))
				return
			}
			apperr.WriteGin(c, err)
			return
		}
		// 画像按操作者角色分档：普通管理员只见基础档，超管额外见敏感档
		// （含解密的完整身份证号，用于配合警方等合规场景）。分档与解密都在
		// service 层做，handler 只负责把 actor 身份传下去。
		actorID, actorRole, ok := requireActor(c)
		if !ok {
			return
		}
		prof, perr := svc.ProfileOf(c.Request.Context(), actorID, actorRole, u)
		if perr != nil {
			apperr.WriteGin(c, perr)
			return
		}
		// 学校同步的完整学籍档案（一卡通、宿舍、紧急联系人、家庭地址等）
		// 也并入本响应——管理端只有一个用户详情入口，不按来源分流。
		// 非超管拿到 nil（service 层已按角色拦），前端据此不渲染该块。
		xsgz, xerr := svc.FullStudentProfile(c.Request.Context(), actorID, actorRole, u.StudentNo)
		if xerr != nil {
			// 学籍档案读失败不应挡住基础信息展示：记日志、该块置空。
			apperr.WriteGin(c, xerr)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"id":        u.ID,
			"studentNo": u.StudentNo,
			"role":      int16(u.Role),
			"status":    int16(u.Status),
			"createdAt": u.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
			"profile":   prof,
			// 学籍档案：未同步或非超管时为 null。
			"studentProfile": xsgz,
		})
	}
}

func adminSetRoleHandler(svc *UserAdminService) gin.HandlerFunc {
	return func(c *gin.Context) {
		actorID, actorRole, ok := requireActor(c)
		if !ok {
			return
		}
		targetID, ok := parseUserID(c)
		if !ok {
			return
		}
		var in struct {
			Role *int16 `json:"role"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.Role == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体需要 role 字段"))
			return
		}
		if err := svc.SetRole(c.Request.Context(), actorID, actorRole, targetID, platform.Role(*in.Role)); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func adminSetStatusHandler(svc *UserAdminService) gin.HandlerFunc {
	return func(c *gin.Context) {
		actorID, actorRole, ok := requireActor(c)
		if !ok {
			return
		}
		targetID, ok := parseUserID(c)
		if !ok {
			return
		}
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.Enabled == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体需要 enabled 字段"))
			return
		}
		if err := svc.SetStatus(c.Request.Context(), actorID, actorRole, targetID, *in.Enabled); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}
