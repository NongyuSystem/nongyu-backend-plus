package xsgz

// 学工 PC 子应用（请假 / 走读 / 文件查询）HTTP 传输层。
//
// 端点总览：
//
//	文件查询
//	  POST /school/xsgz/file-query/list         转发 look-file/page-list
//	  POST /school/xsgz/file-query/detail       转发 look-file（uuid）
//	  GET  /school/xsgz/file-query/resources?groupUuid=  取 PDF 逐页图片组
//	请假
//	  GET  /school/xsgz/leave/config            请假配置
//	  POST /school/xsgz/leave/list              转发 leaveInfo/page
//	  POST /school/xsgz/leave/detail            转发 leaveActivity/detail（uuid）
//	  PUT  /school/xsgz/leave/apply?handleType= 转发 leaveActivity/apply/{handleType}
//	  PUT  /school/xsgz/leave/modify            转发 leaveInfo/modify
//	  PUT  /school/xsgz/leave/cancel            转发 leaveInfo/cancelLeave
//	  PUT  /school/xsgz/leave/report-back       转发 leaveInfo/reportBack
//	  POST /school/xsgz/leave/attachment        转发受保护附件上传
//	校外住宿（走读）
//	  GET  /school/xsgz/day-boarder/batch       当前批次
//	  GET  /school/xsgz/day-boarder/my-applications  我的申请列表
//	  GET  /school/xsgz/day-boarder/application?uuid=  申请详情
//	  POST/PUT /school/xsgz/day-boarder/apply   新建 / 修改申请
//	  POST /school/xsgz/day-boarder/next        流程下一步
//	  GET/POST/PUT /school/xsgz/day-boarder/safety-letter  安全责任承诺书
//	  POST /school/xsgz/day-boarder/attachment  转发受保护附件上传
//
// 所有端点要求 App 会话 + NY1 签名；身份只来自会话上下文。
// 读接口直接返回上游 data（原样 JSON）；写接口统一返回 {"ok":true,"data":...}。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

const (
	portalMaxJSONBodyBytes  = 64 << 10
	portalMaxAttachmentSize = 20 << 20 // 学工前端单文件上限 20 MiB
	portalMultipartMemory   = 1 << 20
)

const (
	portalCodeInvalid       = "invalid_params"
	portalCodePayloadTooBig = "payload_too_large"
	portalCodeSchoolAuth    = "school_auth_required"
	portalCodeUpstreamError = "upstream_error"
	portalCodeRejected      = "request_rejected"
	portalCodeNotFound      = "not_found"
	portalCodeInternal      = "internal_error"
)

type portalErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RegisterPortal 挂载学工 PC 子应用路由。由 app 装配层在依赖就绪后调用。
func RegisterPortal(r gin.IRouter, svc *PortalService) {
	// 文件查询
	r.POST("/school/xsgz/file-query/list", portalBodyReadHandler(svc.FileQueryList))
	r.POST("/school/xsgz/file-query/detail", portalBodyDetailHandler(svc.FileQueryDetail, false))
	r.GET("/school/xsgz/file-query/resources", portalResourcesHandler(svc))
	r.GET("/school/xsgz/file-query/preview", portalPreviewHandler(svc))

	// 请假
	r.GET("/school/xsgz/leave/config", portalSimpleReadHandler(svc.LeaveConfig))
	r.POST("/school/xsgz/leave/list", portalBodyReadHandler(svc.LeaveList))
	r.POST("/school/xsgz/leave/detail", portalBodyDetailHandler(svc.LeaveDetail, true))
	r.PUT("/school/xsgz/leave/apply", portalLeaveApplyHandler(svc))
	r.PUT("/school/xsgz/leave/modify", portalBodyWriteHandler(svc.LeaveModify))
	r.PUT("/school/xsgz/leave/cancel", portalBodyWriteHandler(svc.LeaveCancel))
	r.PUT("/school/xsgz/leave/report-back", portalBodyWriteHandler(svc.LeaveReportBack))
	r.POST("/school/xsgz/leave/attachment", portalAttachmentHandler(portalMaxAttachmentSize, svc.LeaveUploadAttachment))

	// 校外住宿（走读）
	r.GET("/school/xsgz/day-boarder/batch", portalDayBoarderBatchHandler(svc))
	r.GET("/school/xsgz/day-boarder/my-applications", portalDayBoarderMyApplicationsHandler(svc))
	r.GET("/school/xsgz/day-boarder/application", portalDayBoarderDetailHandler(svc))
	r.POST("/school/xsgz/day-boarder/apply", portalBodyWriteHandler(svc.DayBoarderApply))
	r.PUT("/school/xsgz/day-boarder/apply", portalBodyWriteHandler(svc.DayBoarderUpdate))
	r.POST("/school/xsgz/day-boarder/next", portalBodyWriteHandler(svc.DayBoarderNext))
	r.GET("/school/xsgz/day-boarder/safety-letter", portalSimpleReadHandler(svc.DayBoarderSafetyLetterGet))
	r.POST("/school/xsgz/day-boarder/safety-letter", portalSafetyLetterSaveHandler(svc, http.MethodPost))
	r.PUT("/school/xsgz/day-boarder/safety-letter", portalSafetyLetterSaveHandler(svc, http.MethodPut))
	r.POST("/school/xsgz/day-boarder/attachment", portalAttachmentHandler(portalMaxAttachmentSize, svc.DayBoarderUploadAttachment))
}

type portalReadFn func(ctx context.Context, userID string, body []byte) (json.RawMessage, error)
type portalWriteFn func(ctx context.Context, userID string, body []byte) (json.RawMessage, error)

func requirePortalUserID(c *gin.Context) (string, bool) {
	userID := c.GetString(school.CtxUserID)
	if userID == "" {
		c.JSON(http.StatusUnauthorized, portalErrorResponse{
			Code: "unauthorized", Message: "缺少已认证身份",
		})
		return "", false
	}
	return userID, true
}

// readPortalJSONObject 读取 JSON 对象请求体；空体按 {} 处理。
func readPortalJSONObject(c *gin.Context) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, portalMaxJSONBodyBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "读取请求体失败"})
		return nil, false
	}
	if len(raw) > portalMaxJSONBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, portalErrorResponse{Code: portalCodePayloadTooBig, Message: "请求体过大"})
		return nil, false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return []byte(`{}`), true
	}
	if !json.Valid(raw) {
		c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "请求体不是合法 JSON"})
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "请求体必须是 JSON 对象"})
		return nil, false
	}
	return raw, true
}

func writePortalRaw(c *gin.Context, data json.RawMessage) {
	if len(data) == 0 {
		data = json.RawMessage(`null`)
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
}

func writePortalWriteOK(c *gin.Context, data json.RawMessage) {
	if len(data) == 0 {
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": data})
}

// portalSimpleReadHandler 无请求体的读接口。
func portalSimpleReadHandler(read func(ctx context.Context, userID string) (json.RawMessage, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		data, err := read(c.Request.Context(), userID)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

// portalBodyReadHandler JSON 请求体的读接口（分页/筛选条件原样转发）。
func portalBodyReadHandler(read portalReadFn) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		body, ok := readPortalJSONObject(c)
		if !ok {
			return
		}
		data, err := read(c.Request.Context(), userID, body)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

// portalBodyDetailHandler 详情类读接口：要求 JSON 对象里有 uuid。
// needLeaveDefaults 为 true 时给 leaveActivity/detail 补默认 queryDto / isExtend。
func portalBodyDetailHandler(read portalReadFn, needLeaveDefaults bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		body, ok := readPortalJSONObject(c)
		if !ok {
			return
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(body, &obj); err != nil {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "请求体必须是 JSON 对象"})
			return
		}
		uuid := rawJSONString(obj["uuid"])
		if uuid == "" {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "缺少必填字段 uuid"})
			return
		}
		if !validSignUUID(uuid) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "uuid 不合法"})
			return
		}
		if needLeaveDefaults {
			if _, ok := obj["queryDto"]; !ok {
				obj["queryDto"] = json.RawMessage(`{}`)
			}
			if _, ok := obj["isExtend"]; !ok {
				obj["isExtend"] = json.RawMessage(`0`)
			}
			if out, err := json.Marshal(obj); err == nil {
				body = out
			}
		}
		data, err := read(c.Request.Context(), userID, body)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

// portalBodyWriteHandler JSON 请求体的写接口（申请/修改/撤销/销假等原样转发）。
func portalBodyWriteHandler(write portalWriteFn) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		body, ok := readPortalJSONObject(c)
		if !ok {
			return
		}
		data, err := write(c.Request.Context(), userID, body)
		if err != nil {
			writePortalWriteError(c, err)
			return
		}
		writePortalWriteOK(c, data)
	}
}

func portalLeaveApplyHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		handleType := strings.TrimSpace(c.DefaultQuery("handleType", "XS01"))
		if !validHandleType(handleType) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "handleType 不合法"})
			return
		}
		body, ok := readPortalJSONObject(c)
		if !ok {
			return
		}
		data, err := svc.LeaveApply(c.Request.Context(), userID, handleType, body)
		if err != nil {
			writePortalWriteError(c, err)
			return
		}
		writePortalWriteOK(c, data)
	}
}

func portalSafetyLetterSaveHandler(svc *PortalService, method string) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		body, ok := readPortalJSONObject(c)
		if !ok {
			return
		}
		data, err := svc.DayBoarderSafetyLetterSave(c.Request.Context(), userID, method, body)
		if err != nil {
			writePortalWriteError(c, err)
			return
		}
		writePortalWriteOK(c, data)
	}
}

func portalResourcesHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		groupUUID := strings.TrimSpace(c.Query("groupUuid"))
		if groupUUID == "" {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "缺少必填参数 groupUuid"})
			return
		}
		if !validSignUUID(groupUUID) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "groupUuid 不合法"})
			return
		}
		data, err := svc.FileQueryResources(c.Request.Context(), userID, groupUUID)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

// portalPreviewHandler 取文件资源（PDF 页面图片等）的 data URL。
// 上游 data 是 JSON 字符串（data:image/...;base64,...），这里包成 {"dataUrl":"..."}。
func portalPreviewHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		resourceUUID := strings.TrimSpace(c.Query("resourceUuid"))
		if resourceUUID == "" {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "缺少必填参数 resourceUuid"})
			return
		}
		if !validSignUUID(resourceUUID) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "resourceUuid 不合法"})
			return
		}
		data, err := svc.FileQueryPreview(c.Request.Context(), userID, resourceUUID)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		var dataURL string
		if err := json.Unmarshal(data, &dataURL); err != nil {
			writePortalRaw(c, data)
			return
		}
		if dataURL == "" {
			c.JSON(http.StatusNotFound, portalErrorResponse{Code: portalCodeNotFound, Message: "资源不存在或不可预览"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"dataUrl": dataURL})
	}
}

func portalDayBoarderBatchHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		data, err := svc.DayBoarderBatch(c.Request.Context(), userID)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

func portalDayBoarderMyApplicationsHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		data, err := svc.DayBoarderMyApplications(c.Request.Context(), userID)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

func portalDayBoarderDetailHandler(svc *PortalService) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		uuid := strings.TrimSpace(c.Query("uuid"))
		if uuid == "" {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "缺少必填参数 uuid"})
			return
		}
		if !validSignUUID(uuid) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "uuid 不合法"})
			return
		}
		data, err := svc.DayBoarderDetail(c.Request.Context(), userID, uuid)
		if err != nil {
			writePortalReadError(c, err)
			return
		}
		writePortalRaw(c, data)
	}
}

// portalAttachmentHandler 通用的附件上传代理：multipart 的 file（兼容 files）+ 可选 groupId。
func portalAttachmentHandler(maxBytes int64,
	upload func(ctx context.Context, userID, groupID, fileName string, content []byte) (json.RawMessage, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requirePortalUserID(c)
		if !ok {
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+portalMultipartMemory)
		if err := c.Request.ParseMultipartForm(portalMultipartMemory); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				c.JSON(http.StatusRequestEntityTooLarge, portalErrorResponse{Code: portalCodePayloadTooBig, Message: "文件过大（上限 20 MiB）"})
				return
			}
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "请使用 multipart/form-data 上传文件"})
			return
		}
		header, err := c.FormFile("file")
		if err != nil {
			header, err = c.FormFile("files")
		}
		if err != nil || header == nil {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "缺少上传文件字段 file"})
			return
		}
		if header.Size > maxBytes {
			c.JSON(http.StatusRequestEntityTooLarge, portalErrorResponse{Code: portalCodePayloadTooBig, Message: "文件过大（上限 20 MiB）"})
			return
		}
		groupID := strings.TrimSpace(c.PostForm("groupId"))
		if groupID == "" {
			groupID = newGroupID()
			if groupID == "" {
				c.JSON(http.StatusInternalServerError, portalErrorResponse{Code: portalCodeInternal, Message: "内部错误"})
				return
			}
		} else if !validGroupID(groupID) {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "groupId 不合法"})
			return
		}
		f, err := header.Open()
		if err != nil {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "读取上传文件失败"})
			return
		}
		defer func() { _ = f.Close() }()
		content, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "读取上传文件失败"})
			return
		}
		if int64(len(content)) > maxBytes {
			c.JSON(http.StatusRequestEntityTooLarge, portalErrorResponse{Code: portalCodePayloadTooBig, Message: "文件过大（上限 20 MiB）"})
			return
		}
		data, err := upload(c.Request.Context(), userID, groupID, header.Filename, content)
		if err != nil {
			writePortalWriteError(c, err)
			return
		}
		resp := gin.H{"ok": true, "groupId": groupID}
		if len(data) > 0 {
			resp["data"] = data
		}
		c.JSON(http.StatusOK, resp)
	}
}

func writePortalReadError(c *gin.Context, err error) {
	if errors.Is(err, ErrInvalidUUID) {
		c.JSON(http.StatusBadRequest, portalErrorResponse{Code: portalCodeInvalid, Message: "uuid 不合法"})
		return
	}
	if errors.Is(err, ErrSchoolAuth) || errors.Is(err, ErrUpstreamAuth) {
		c.JSON(http.StatusUnauthorized, portalErrorResponse{
			Code: portalCodeSchoolAuth, Message: "学校登录态已失效，请重新完成学校统一身份认证登录",
		})
		return
	}
	c.JSON(http.StatusBadGateway, portalErrorResponse{Code: portalCodeUpstreamError, Message: "学工系统暂时不可用"})
}

func writePortalWriteError(c *gin.Context, err error) {
	if errors.Is(err, ErrSchoolAuth) || errors.Is(err, ErrUpstreamAuth) {
		c.JSON(http.StatusUnauthorized, portalErrorResponse{
			Code: portalCodeSchoolAuth, Message: "学校登录态已失效，请重新完成学校统一身份认证登录",
		})
		return
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		c.JSON(http.StatusBadRequest, portalErrorResponse{
			Code: portalCodeRejected, Message: truncateMessage(ue.Message),
		})
		return
	}
	c.JSON(http.StatusBadGateway, portalErrorResponse{Code: portalCodeUpstreamError, Message: "学工系统暂时不可用"})
}
