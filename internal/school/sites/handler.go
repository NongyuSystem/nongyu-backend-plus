package sites

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/server"
)

// RegisterSession 挂载 App 侧两个只读路由（需会话 + 全局 NY1 签名）：
//
//	GET /school/sites              站点列表（客户端只认 data）
//	GET /school/sites/:id/cookies  按请求链路拿 cookie（后端跑链路 + 缓存）
func RegisterSession(r gin.IRouter, svc *Service) {
	r.GET(BasePath, listHandler(svc))
	r.GET(BasePath+"/:id/cookies", cookiesHandler(svc))
}

// RegisterAdmin 挂载管理端 CRUD（由装配层套 adminGroup）。
func RegisterAdmin(r gin.IRouter, svc *Service) {
	r.GET(AdminBasePath, adminListHandler(svc))
	r.POST(AdminBasePath, adminCreateHandler(svc))
	r.PATCH(AdminBasePath+"/:id", adminUpdateHandler(svc))
	r.DELETE(AdminBasePath+"/:id", adminDeleteHandler(svc))
}

// listResponse 是 /school/sites 的响应信封，客户端只认 data。
type listResponse struct {
	Data []SiteView `json:"data"`
}

func listHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.List(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, listResponse{Data: items})
	}
}

func parseSiteID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "id 必须是正整数"))
		return 0, false
	}
	return id, true
}

func writeRepoErr(c *gin.Context, err error) {
	if errors.Is(err, ErrNotFound) {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "站点不存在"))
		return
	}
	apperr.WriteGin(c, err)
}

func cookiesHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseSiteID(c)
		if !ok {
			return
		}
		userID, _ := server.CurrentUserID(c)
		resp, err := svc.Cookies(c.Request.Context(), strconv.FormatInt(userID, 10), id, c.GetHeader(HeaderCampusNetwork))
		if err != nil {
			writeRepoErr(c, err)
			return
		}
		c.JSON(http.StatusOK, resp)
	}
}

// ── 管理端 ────────────────────────────────────────────────────

type siteRequest struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	SortOrder   int    `json:"sortOrder"`
	Enabled     bool   `json:"enabled"`
	Steps       []Step `json:"steps"`
}

func (r siteRequest) input() SaveInput {
	return SaveInput{
		Name: r.Name, URL: r.URL, Description: r.Description,
		SortOrder: r.SortOrder, Enabled: r.Enabled, Steps: r.Steps,
	}
}

func adminListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.AdminListWithSteps(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if items == nil {
			items = []AdminSiteView{}
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func adminCreateHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req siteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		site, err := svc.Create(c.Request.Context(), req.input())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, site)
	}
}

func adminUpdateHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseSiteID(c)
		if !ok {
			return
		}
		var req siteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		site, err := svc.Update(c.Request.Context(), id, req.input())
		if err != nil {
			writeRepoErr(c, err)
			return
		}
		c.JSON(http.StatusOK, site)
	}
}

func adminDeleteHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseSiteID(c)
		if !ok {
			return
		}
		if err := svc.Delete(c.Request.Context(), id); err != nil {
			writeRepoErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}
