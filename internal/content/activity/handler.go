package activity

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/pagination"
)

const (
	coverMultipartOverhead = 64 << 10
	distMultipartOverhead  = 1 << 20
)

// UserIDFunc 从请求上下文提取当前已认证用户 ID。
//
// 由装配层注入，避免活动域直接 import server 或身份域。
type UserIDFunc func(*gin.Context) (int64, bool)

// RegisterPublic 挂载活动域的公开只读路由（列表、详情、封面、独立前端托管、公开统计）。
func RegisterPublic(r gin.IRouter, svc *Service) {
	r.GET("/activities", publicListHandler(svc))
	r.GET("/activities/:id", publicGetHandler(svc))
	r.GET("/activities/:id/cover", coverHandler(svc))
	// 单独处理 /page 到 /page/ 的 302 重定向，保证独立前端 HTML 内的相对路径（如 ./assets/app.js）
	// 始终基于 /activities/:id/page/ 解析，而不是回退到 /activities/:id/。
	r.GET("/activities/:id/page", pageRedirectHandler())
	r.GET("/activities/:id/page/*filepath", pageAssetHandler(svc))
	r.GET("/activities/:id/records/stats", publicStatsHandler(svc))
}

// RegisterSession 挂载需要登录态的用户侧路由（提交临时表单记录、查询我的记录）。
//
// fail-closed：userIDOf 为 nil 或未取到有效用户 ID 时一律返回 401。
func RegisterSession(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	r.POST("/activities/:id/records", submitRecordHandler(svc, userIDOf))
	r.GET("/activities/:id/records/me", myRecordsHandler(svc, userIDOf))
}

// RegisterAdmin 挂载管理端全生命周期路由。
//
// 鉴权与管理员角色判定由装配层路由组中间件负责，本包不重复判权。
func RegisterAdmin(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	r.POST("/admin/activities", adminCreateHandler(svc, userIDOf))
	r.GET("/admin/activities", adminListHandler(svc))
	r.GET("/admin/activities/:id", adminGetHandler(svc))
	r.PATCH("/admin/activities/:id", adminUpdateHandler(svc))
	r.DELETE("/admin/activities/:id", adminDeleteHandler(svc))
	r.POST("/admin/activities/:id/cover", adminUploadCoverHandler(svc))
	r.POST("/admin/activities/:id/dist", adminUploadDistHandler(svc))
	r.POST("/admin/activities/:id/publish", adminPublishHandler(svc))
	r.POST("/admin/activities/:id/unpublish", adminUnpublishHandler(svc))
	r.GET("/admin/activities/:id/records", adminListRecordsHandler(svc))
	r.DELETE("/admin/activities/:id/records", adminClearRecordsHandler(svc))
}

// ---------- 响应视图 ----------

type publicView struct {
	ID            int64          `json:"id"`
	Title         string         `json:"title"`
	Summary       string         `json:"summary"`
	Description   string         `json:"description"`
	Location      string         `json:"location"`
	StartsAt      time.Time      `json:"startsAt"`
	EndsAt        time.Time      `json:"endsAt"`
	CoverURL      string         `json:"coverUrl,omitempty"`
	PageURL       string         `json:"pageUrl,omitempty"`
	TempSchema    []FieldSpec    `json:"tempSchema,omitempty"`
	UniquePerUser bool           `json:"uniquePerUser"`
	Extra         map[string]any `json:"extra,omitempty"`
	PublishedAt   *time.Time     `json:"publishedAt,omitempty"`
}

type adminView struct {
	ID             int64          `json:"id"`
	Title          string         `json:"title"`
	Summary        string         `json:"summary"`
	Description    string         `json:"description"`
	Location       string         `json:"location"`
	StartsAt       time.Time      `json:"startsAt"`
	EndsAt         time.Time      `json:"endsAt"`
	CoverObjectKey string         `json:"coverObjectKey,omitempty"`
	CoverURL       string         `json:"coverUrl,omitempty"`
	DistPrefix     string         `json:"distPrefix,omitempty"`
	PageURL        string         `json:"pageUrl,omitempty"`
	Status         Status         `json:"status"`
	TempTableName  string         `json:"tempTableName,omitempty"`
	TempSchema     []FieldSpec    `json:"tempSchema,omitempty"`
	UniquePerUser  bool           `json:"uniquePerUser"`
	Extra          map[string]any `json:"extra,omitempty"`
	PublishedAt    *time.Time     `json:"publishedAt,omitempty"`
	CreatedBy      int64          `json:"createdBy"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
}

func toPublicView(a *Activity) publicView {
	return publicView{
		ID:            a.ID,
		Title:         a.Title,
		Summary:       a.Summary,
		Description:   a.Description,
		Location:      a.Location,
		StartsAt:      a.StartsAt,
		EndsAt:        a.EndsAt,
		CoverURL:      a.CoverURL(),
		PageURL:       a.PageURL(),
		TempSchema:    a.TempSchema,
		UniquePerUser: a.UniquePerUser,
		Extra:         a.Extra,
		PublishedAt:   a.PublishedAt,
	}
}

func toAdminView(a *Activity) adminView {
	return adminView{
		ID:             a.ID,
		Title:          a.Title,
		Summary:        a.Summary,
		Description:    a.Description,
		Location:       a.Location,
		StartsAt:       a.StartsAt,
		EndsAt:         a.EndsAt,
		CoverObjectKey: a.CoverObjectKey,
		CoverURL:       a.CoverURL(),
		DistPrefix:     a.DistPrefix,
		PageURL:        a.PageURL(),
		Status:         a.Status,
		TempTableName:  a.TempTableName,
		TempSchema:     a.TempSchema,
		UniquePerUser:  a.UniquePerUser,
		Extra:          a.Extra,
		PublishedAt:    a.PublishedAt,
		CreatedBy:      a.CreatedBy,
		CreatedAt:      a.CreatedAt,
		UpdatedAt:      a.UpdatedAt,
	}
}

// ---------- 公开读 handler ----------

func publicListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		after, err := decodeCursor(c.Query("cursor"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		res, err := svc.ListPublished(c.Request.Context(), after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items := make([]publicView, 0, len(res.Items))
		for _, a := range res.Items {
			items = append(items, toPublicView(a))
		}
		out := gin.H{"items": items}
		if res.Next != nil {
			out["next"] = encodeCursor(*res.Next)
		}
		c.JSON(http.StatusOK, out)
	}
}

func publicGetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		a, err := svc.GetPublic(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toPublicView(a))
	}
}

func coverHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		rc, ct, err := svc.OpenCover(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer func() { _ = rc.Close() }()

		c.Header("Content-Type", ct)
		c.Header("Content-Disposition", "inline")
		c.Header("Cache-Control", "no-cache")
		c.Status(http.StatusOK)
		if _, err := io.Copy(c.Writer, rc); err != nil {
			_ = c.Error(err)
		}
	}
}

func pageRedirectHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.Redirect(http.StatusFound, fmt.Sprintf("/activities/%d/page/", id))
	}
}

func pageAssetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		rc, ct, err := svc.OpenDistFile(c.Request.Context(), id, c.Param("filepath"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer func() { _ = rc.Close() }()

		c.Header("Content-Type", ct)
		c.Header("Content-Disposition", "inline")
		c.Header("Cache-Control", "no-cache")
		c.Status(http.StatusOK)
		if _, err := io.Copy(c.Writer, rc); err != nil {
			_ = c.Error(err)
		}
	}
}

func publicStatsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		stats, err := svc.RecordStats(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, stats)
	}
}

// ---------- 会话用户 handler ----------

func requireUserID(c *gin.Context, userIDOf UserIDFunc) (int64, bool) {
	if userIDOf == nil {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "请先登录"))
		return 0, false
	}
	uid, ok := userIDOf(c)
	if !ok || uid <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "请先登录"))
		return 0, false
	}
	return uid, true
}

func submitRecordHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUserID(c, userIDOf)
		if !ok {
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var payload map[string]any
		if err := c.ShouldBindJSON(&payload); err != nil || payload == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体必须为 JSON 对象"))
			return
		}
		rec, err := svc.SubmitRecord(c.Request.Context(), id, uid, payload)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, rec)
	}
}

func myRecordsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUserID(c, userIDOf)
		if !ok {
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items, err := svc.MyRecords(c.Request.Context(), id, uid, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if items == nil {
			items = []*TempRecord{}
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

// ---------- 管理端 handler ----------

func adminCreateHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		var actorID int64
		if userIDOf != nil {
			if uid, ok := userIDOf(c); ok && uid > 0 {
				actorID = uid
			}
		}
		var in CreateInput
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		a, err := svc.Create(c.Request.Context(), in, actorID)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, toAdminView(a))
	}
}

func adminListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		after, err := decodeCursor(c.Query("cursor"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		status := Status(c.Query("status"))
		res, err := svc.ListAdmin(c.Request.Context(), status, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items := make([]adminView, 0, len(res.Items))
		for _, a := range res.Items {
			items = append(items, toAdminView(a))
		}
		out := gin.H{"items": items}
		if res.Next != nil {
			out["next"] = encodeCursor(*res.Next)
		}
		c.JSON(http.StatusOK, out)
	}
}

func adminGetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		a, err := svc.GetAdmin(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toAdminView(a))
	}
}

func adminUpdateHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var in UpdateInput
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		a, err := svc.Update(c.Request.Context(), id, in)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toAdminView(a))
	}
}

func adminDeleteHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.Delete(c.Request.Context(), id); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func adminUploadCoverHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxCoverBytes+coverMultipartOverhead)
		fh, err := c.FormFile("file")
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeAttachmentTooLarge, "封面图片超过上限"))
				return
			}
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 file 上传字段"))
			return
		}
		f, err := fh.Open()
		if err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "打开上传文件失败"))
			return
		}
		defer func() { _ = f.Close() }()

		res, err := svc.UploadCover(c.Request.Context(), id, f, fh.Size, fh.Filename)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, res)
	}
}

func adminUploadDistHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxDistZipBytes+distMultipartOverhead)
		fh, err := c.FormFile("file")
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "压缩包超过上限"))
				return
			}
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 file 上传字段"))
			return
		}
		if fh.Size > MaxDistZipBytes {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "压缩包超过 %d 字节上限", MaxDistZipBytes))
			return
		}
		f, err := fh.Open()
		if err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "打开上传文件失败"))
			return
		}
		defer func() { _ = f.Close() }()

		zipBytes, err := io.ReadAll(io.LimitReader(f, MaxDistZipBytes+1))
		if err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "读取压缩包失败"))
			return
		}
		if int64(len(zipBytes)) > MaxDistZipBytes {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "压缩包超过 %d 字节上限", MaxDistZipBytes))
			return
		}

		res, err := svc.UploadDist(c.Request.Context(), id, zipBytes)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, res)
	}
}

func adminPublishHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		a, err := svc.Publish(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toAdminView(a))
	}
}

func adminUnpublishHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		a, err := svc.Unpublish(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toAdminView(a))
	}
}

func adminListRecordsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var afterID int64
		if raw := c.Query("afterId"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "afterId 非法"))
				return
			}
			afterID = v
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items, nextAfterID, err := svc.AdminListRecords(c.Request.Context(), id, afterID, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if items == nil {
			items = []*TempRecord{}
		}
		out := gin.H{"items": items}
		if nextAfterID > 0 {
			out["nextAfterId"] = nextAfterID
		}
		c.JSON(http.StatusOK, out)
	}
}

func adminClearRecordsHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.AdminClearRecords(c.Request.Context(), id); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// ---------- 参数解析辅助 ----------

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "活动 id 非法")
	}
	return id, nil
}

func parseLimit(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "limit 必须为正整数")
	}
	return n, nil
}

func encodeCursor(c PageCursor) string {
	return pagination.Encode(pagination.Cursor{Time: c.Time, ID: c.ID})
}

func decodeCursor(raw string) (PageCursor, error) {
	cur, ok := pagination.Decode(raw)
	if !ok {
		return PageCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "分页游标非法")
	}
	return PageCursor{Time: cur.Time, ID: cur.ID}, nil
}
