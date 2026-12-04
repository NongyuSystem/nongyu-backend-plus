package sites

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// RegisterSession 挂载 App 侧只读路由（需会话 + 全局 NY1 签名）。
func RegisterSession(r gin.IRouter, svc *Service) {
	r.GET(BasePath, listHandler(svc))
	r.GET(BasePath+"/:id/cookies", cookiesHandler(svc))
	r.GET(BasePath+"/:id/webvpn", webvpnHandler(svc))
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

// writeRepoErr 把仓储的 ErrNotFound 映射成 404。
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
		guide, err := svc.CookieGuide(c.Request.Context(), id)
		if err != nil {
			writeRepoErr(c, err)
			return
		}
		c.JSON(http.StatusOK, guide)
	}
}

func webvpnHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseSiteID(c)
		if !ok {
			return
		}
		st, err := svc.WebVPN(c.Request.Context(), id, c.GetHeader(HeaderCampusNetwork))
		if err != nil {
			writeRepoErr(c, err)
			return
		}
		c.JSON(http.StatusOK, st)
	}
}

// ── 管理端 ────────────────────────────────────────────────────

type siteRequest struct {
	Name        string       `json:"name"`
	URL         string       `json:"url"`
	Description string       `json:"description"`
	SortOrder   int          `json:"sortOrder"`
	Enabled     bool         `json:"enabled"`
	Steps       []CookieStep `json:"steps"`
}

func (r siteRequest) input() CreateInput {
	return CreateInput{
		Name: r.Name, URL: r.URL, Description: r.Description,
		SortOrder: r.SortOrder, Enabled: r.Enabled, Steps: r.Steps,
	}
}

func adminListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.AdminList(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if items == nil {
			items = []Site{}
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
