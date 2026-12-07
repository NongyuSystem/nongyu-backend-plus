package about

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// LatestVersionCodeFunc 取「当前最新发布的 versionCode」（由装配层注入）。
//
// 为什么不直接 import release 域：about 只需要一个整数，为此建立域间
// 依赖会让「版本历史」被动绑定到安装包发布的所有细节上；注入一个函数，
// 没有发布域时也能正常返回历史（所有条目 current=false）。
// 第二个返回值 false 表示「查不到」，与「查到 0」区分开。
type LatestVersionCodeFunc func(c *gin.Context) (int64, bool)

// ---------- 路由注册 ----------

// RegisterSession 挂载 App 侧只读路由。
//
// 与 release 域同一口径：**用户会话必需**（不进 publicReadablePaths，
// 见 Spec #80 的「已知边界」）；请求签名由装配层的全局中间件要求。
func RegisterSession(r gin.IRouter, svc *Service, latestVersion LatestVersionCodeFunc) {
	if latestVersion == nil {
		latestVersion = func(*gin.Context) (int64, bool) { return 0, false }
	}
	r.GET(HistoryPath, historyHandler(svc, latestVersion))
	r.GET(HonorsPath, honorsHandler(svc))
	r.GET(ContributorsPath, contributorsHandler(svc))
	r.GET(AgreementsPath, agreementsHandler(svc))
}

// RegisterAdmin 挂载管理端写入路由。
//
// 调用方（装配层）负责把这里挂到已套 RevocableAuthMiddleware(ScopeAdmin)
// + server.AdminOnly 的路由组上——本包不重复做鉴权。
func RegisterAdmin(r gin.IRouter, svc *Service) {
	r.GET(AdminBasePath+"/history", adminHistoryHandler(svc))
	r.POST(AdminBasePath+"/history", adminCreateHistoryHandler(svc))
	r.PATCH(AdminBasePath+"/history/:id", adminUpdateHistoryHandler(svc))
	r.DELETE(AdminBasePath+"/history/:id", adminDeleteHistoryHandler(svc))
	r.POST(AdminBasePath+"/honors", adminCreateHonorHandler(svc))
	r.PATCH(AdminBasePath+"/honors/:id", adminUpdateHonorHandler(svc))
	r.DELETE(AdminBasePath+"/honors/:id", adminDeleteHonorHandler(svc))
	r.POST(AdminBasePath+"/contributors", adminCreateContributorHandler(svc))
	r.PATCH(AdminBasePath+"/contributors/:id", adminUpdateContributorHandler(svc))
	r.DELETE(AdminBasePath+"/contributors/:id", adminDeleteContributorHandler(svc))
	r.GET(AdminBasePath+"/agreements", adminAgreementsHandler(svc))
	r.PUT(AdminBasePath+"/agreements/:key", adminUpsertAgreementHandler(svc))
}

// ---------- 响应形状 ----------

// historyResponse 包一层对象而不是裸数组。
//
// 裸数组无法在不破坏客户端的前提下追加顶层字段（例如将来的 fetchedAt
// 或「历史共几页」）；about 的历史天然会带「当前版本」这类顶层上下文，
// 所以从一开始就给一个可扩展的外壳。
type historyResponse struct {
	// CurrentVersionCode 是当前最新发布的 versionCode，0 表示还没有任何发布。
	CurrentVersionCode int64          `json:"currentVersionCode"`
	Groups             []HistoryGroup `json:"groups"`
}

type honorsResponse struct {
	Items []Honor `json:"items"`
}

type contributorsResponse struct {
	Items []Contributor `json:"items"`
}

type agreementsResponse struct {
	Items []Agreement `json:"items"`
}

// ---------- App 侧 handler ----------

// historyHandler 返回按大版本分组的历史。
//
// 在这里现取 currentVersionCode 而不是落库冗余：冗余字段会在「发布新版
// 但历史没同步」时让 current 指向旧版本，而这种不一致没有自动修复途径。
func historyHandler(svc *Service, latestVersion LatestVersionCodeFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		code, _ := latestVersion(c)
		groups, err := svc.History(c.Request.Context(), code)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, historyResponse{CurrentVersionCode: code, Groups: groups})
	}
}

func honorsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.Honors(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, honorsResponse{Items: items})
	}
}

func contributorsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.Contributors(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, contributorsResponse{Items: items})
	}
}

func agreementsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.Agreements(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, agreementsResponse{Items: items})
	}
}

// ---------- 管理端 handler ----------

// adminHistoryItem 是管理端读历史时的形状（含分组与排序键）。
type adminHistoryItem struct {
	ID          int64    `json:"id"`
	MajorTitle  string   `json:"majorTitle"`
	MajorSort   int      `json:"majorSort"`
	Summary     string   `json:"summary,omitempty"`
	VersionCode int64    `json:"versionCode"`
	VersionName string   `json:"versionName"`
	Title       string   `json:"title"`
	Notes       []string `json:"notes"`
	ReleasedAt  string   `json:"releasedAt,omitempty"`
	SortOrder   int      `json:"sortOrder"`
}

func adminHistoryHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		rows, err := svc.repo.HistoryItems(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := make([]adminHistoryItem, 0, len(rows))
		for _, r := range rows {
			notes := r.Notes
			if notes == nil {
				notes = []string{}
			}
			out = append(out, adminHistoryItem{
				ID: r.ID, MajorTitle: r.MajorTitle, MajorSort: r.MajorSort,
				Summary: r.Summary, VersionCode: r.VersionCode, VersionName: r.VersionName,
				Title: r.Title, Notes: notes, ReleasedAt: r.ReleasedAt, SortOrder: r.SortOrder,
			})
		}
		c.JSON(http.StatusOK, gin.H{"items": out})
	}
}

// createHistoryRequest 是新增历史条目的请求体。
type createHistoryRequest struct {
	MajorTitle  string   `json:"majorTitle"`
	MajorSort   int      `json:"majorSort"`
	Summary     string   `json:"summary"`
	VersionCode int64    `json:"versionCode"`
	VersionName string   `json:"versionName"`
	Title       string   `json:"title"`
	Notes       []string `json:"notes"`
	ReleasedAt  string   `json:"releasedAt"`
	SortOrder   int      `json:"sortOrder"`
}

func adminCreateHistoryHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req createHistoryRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		rec := HistoryRecord{
			MajorTitle: req.MajorTitle, MajorSort: req.MajorSort, Summary: req.Summary,
			VersionCode: req.VersionCode, VersionName: req.VersionName, Title: req.Title,
			Notes: req.Notes, ReleasedAt: req.ReleasedAt, SortOrder: req.SortOrder,
		}
		if err := svc.CreateHistoryItem(c.Request.Context(), &rec); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"id": rec.ID})
	}
}

func adminCreateHonorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req honorRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		h := req.toHonor(0)
		h.Title = strings.TrimSpace(h.Title)
		if err := svc.CreateHonor(c.Request.Context(), &h); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		// 回显用管理端请求体形状（含 sortOrder），与更新端点一致；
		// 不能直接 c.JSON(h)，那会把 App 视图的 json:"-" 语义带进来丢掉 sortOrder。
		c.JSON(http.StatusCreated, gin.H{
			"id": h.ID, "title": h.Title, "issuer": h.Issuer, "level": h.Level,
			"date": h.Date, "description": h.Description, "iconUrl": h.IconURL,
			"sortOrder": h.SortOrder,
		})
	}
}

func adminCreateContributorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req contributorRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		p := req.toContributor(0)
		if err := svc.CreateContributor(c.Request.Context(), &p); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		// 回显含 sortOrder，理由同荣誉。
		c.JSON(http.StatusCreated, gin.H{
			"id": p.ID, "group": p.Group, "avatarUrl": p.AvatarURL,
			"name": p.Name, "role": p.Role, "contribution": p.Contribution,
			"sortOrder": p.SortOrder,
		})
	}
}

func adminAgreementsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.Agreements(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, agreementsResponse{Items: items})
	}
}

// upsertAgreementRequest 是条款写入的请求体；key 从路径取，不信 body。
type upsertAgreementRequest struct {
	Title   string `json:"title"`
	Kind    string `json:"kind"`
	Content string `json:"content"`
	Version string `json:"version"`
	Sort    int    `json:"sort"`
}

func adminUpsertAgreementHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req upsertAgreementRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		a := Agreement{
			Key: c.Param("key"), Title: req.Title, Kind: req.Kind,
			Content: req.Content, Version: req.Version,
		}
		if err := svc.UpsertAgreement(c.Request.Context(), &a); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	}
}

// ── 管理端删除 ───────────────────────────────────────────────

func parseAboutID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "id 必须是正整数"))
		return 0, false
	}
	return id, true
}

// writeAboutErr 把仓储的 ErrNotFound 映射成 404，其余按统一错误处理。
func writeAboutErr(c *gin.Context, err error) {
	if errors.Is(err, ErrNotFound) {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "记录不存在"))
		return
	}
	apperr.WriteGin(c, err)
}

func adminDeleteHistoryHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		if err := svc.DeleteHistoryItem(c.Request.Context(), id); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func adminDeleteHonorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		if err := svc.DeleteHonor(c.Request.Context(), id); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func adminDeleteContributorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		if err := svc.DeleteContributor(c.Request.Context(), id); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ── 管理端更新 ───────────────────────────────────────────────

func adminUpdateHistoryHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		var req createHistoryRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		rec := HistoryRecord{
			MajorTitle: req.MajorTitle, MajorSort: req.MajorSort, Summary: req.Summary,
			VersionCode: req.VersionCode, VersionName: req.VersionName, Title: req.Title,
			Notes: req.Notes, ReleasedAt: req.ReleasedAt, SortOrder: req.SortOrder,
		}
		if err := svc.UpdateHistoryItem(c.Request.Context(), id, &rec); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "id": id})
	}
}

// honorRequest 是管理端写入荣誉的请求体。
//
// 为什么不用 Honor 直接绑定：Honor.SortOrder 的 tag 是 `json:"-"`，
// 因为 App 侧的 /about/honors 直接序列化 []Honor，不应把内部排序权重暴露给读者。
// 但管理端**必须**能读写它，否则编辑时 sortOrder 恒为 0，
// 一改就把排序打回最前（曾经的真实缺陷）。
// 用独立请求体把「App 视图」与「管理端可写字段」分开，两边都正确。
type honorRequest struct {
	Title       string `json:"title"`
	Issuer      string `json:"issuer"`
	Level       string `json:"level"`
	Date        string `json:"date"`
	Description string `json:"description"`
	IconURL     string `json:"iconUrl"`
	SortOrder   int    `json:"sortOrder"`
}

func (r honorRequest) toHonor(id int64) Honor {
	return Honor{
		ID: id, Title: r.Title, Issuer: r.Issuer, Level: r.Level,
		Date: r.Date, Description: r.Description, IconURL: r.IconURL,
		SortOrder: r.SortOrder,
	}
}

func adminUpdateHonorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		var req honorRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		h := req.toHonor(id)
		if err := svc.UpdateHonor(c.Request.Context(), id, &h); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "id": id})
	}
}

// contributorRequest 是管理端写入人员的请求体。理由同 honorRequest：
// Contributor.SortOrder 是 `json:"-"`（App 视图不暴露排序权重），
// 管理端要用独立请求体才能读写它。
type contributorRequest struct {
	Group        string `json:"group"`
	AvatarURL    string `json:"avatarUrl"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	Contribution string `json:"contribution"`
	SortOrder    int    `json:"sortOrder"`
}

func (r contributorRequest) toContributor(id int64) Contributor {
	return Contributor{
		ID: id, Group: r.Group, AvatarURL: r.AvatarURL, Name: r.Name,
		Role: r.Role, Contribution: r.Contribution, SortOrder: r.SortOrder,
	}
}

func adminUpdateContributorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := parseAboutID(c)
		if !ok {
			return
		}
		var req contributorRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		p := req.toContributor(id)
		if err := svc.UpdateContributor(c.Request.Context(), id, &p); err != nil {
			writeAboutErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "id": id})
	}
}
