package chat

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// UserIDFunc 从请求上下文取当前会话用户，与 message.UserIDFunc 同签名。
//
// 为什么由装配层注入而不是本包直接读 context：会话身份属 server / 身份域，
// 业务域不 import 它们（README「架构约束」）。返回 (id, false) 表示未登录，
// handler 一律 fail-closed 返回 401。
type UserIDFunc func(*gin.Context) (int64, bool)

// Register 挂载实时聊天域的全部 HTTP 与 WebSocket 端点。
//
// 鉴权由装配层把 Register 挂在已套会话中间件的路由组上，同时本包用
// userIDOf 做二次 fail-closed 校验；hub 可为 nil（此时 /chat/ws 返回 404）。
func Register(r gin.IRouter, svc *Service, hub *Hub, userIDOf UserIDFunc) {
	if userIDOf == nil {
		// fail-closed：未注入取用户函数时全部拒绝。
		userIDOf = func(*gin.Context) (int64, bool) { return 0, false }
	}
	r.POST("/chat/attachments", uploadAttachmentHandler(svc, userIDOf))
	r.POST("/chat/conversations/direct", openDirectHandler(svc, userIDOf))
	r.POST("/chat/conversations/group", createGroupHandler(svc, userIDOf))
	r.GET("/chat/conversations", listConversationsHandler(svc, userIDOf))
	r.GET("/chat/conversations/:id", getConversationHandler(svc, userIDOf))
	r.POST("/chat/conversations/:id/members", addMembersHandler(svc, userIDOf))
	r.DELETE("/chat/conversations/:id/members/:userId", removeMemberHandler(svc, userIDOf))
	r.GET("/chat/conversations/:id/messages", listMessagesHandler(svc, userIDOf))
	r.POST("/chat/conversations/:id/messages", sendMessageHandler(svc, userIDOf))
	r.POST("/chat/conversations/:id/read", markReadHandler(svc, userIDOf))
	r.GET("/chat/unread-count", unreadTotalHandler(svc, userIDOf))
	r.GET("/chat/ws", wsHandler(svc, hub, userIDOf))
}

// maxMultipartOverhead 是 multipart 边界与头部允许的额外字节。
const maxMultipartOverhead = 64 << 10

func uploadAttachmentHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		// 用 MaxBytesReader 包住整个请求体，避免恶意超大请求耗尽内存；
		// 逐 part 流式读取而非 ParseMultipartForm，不落临时盘。
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxImageBytes+maxMultipartOverhead)
		mr, err := c.Request.MultipartReader()
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "图片不能超过 %dMB", MaxImageBytes>>20))
				return
			}
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnsupportedMedia, "请求不是 multipart/form-data"))
			return
		}
		var file io.Reader
		var filename string
		for {
			part, perr := mr.NextPart()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(perr, &maxErr) {
					apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "图片不能超过 %dMB", MaxImageBytes>>20))
					return
				}
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "multipart 读取失败"))
				return
			}
			if part.FormName() == "file" {
				file = part
				filename = part.FileName()
				break
			}
			_ = part.Close()
		}
		if file == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 file 字段"))
			return
		}
		// size 传 -1：Service 内部用 LimitReader(MaxImageBytes+1) 兜底真实字节数，不信客户端声明。
		res, err := svc.UploadAttachment(c.Request.Context(), me, file, -1, filename)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "图片不能超过 %dMB", MaxImageBytes>>20))
				return
			}
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, res)
	}
}

type openDirectRequest struct {
	PeerID int64 `json:"peerId"`
}

func openDirectHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		var req openDirectRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		conv, err := svc.OpenDirect(c.Request.Context(), me, req.PeerID)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, conv)
	}
}

type createGroupRequest struct {
	Title     string  `json:"title"`
	MemberIDs []int64 `json:"memberIds"`
}

func createGroupHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		var req createGroupRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		conv, err := svc.CreateGroup(c.Request.Context(), me, req.Title, req.MemberIDs)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, conv)
	}
}

func listConversationsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		limit, err := parseOptionalInt(c.Query("limit"), "limit 非法")
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		page, err := svc.ListConversations(c.Request.Context(), me, c.Query("cursor"), limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

func getConversationHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		conv, err := svc.GetConversation(c.Request.Context(), me, convID)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, conv)
	}
}

type addMembersRequest struct {
	UserIDs []int64 `json:"userIds"`
}

func addMembersHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var req addMembersRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		conv, err := svc.AddMembers(c.Request.Context(), me, convID, req.UserIDs)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, conv)
	}
}

func removeMemberHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		targetID, err := parsePositiveID(c.Param("userId"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.RemoveMember(c.Request.Context(), me, convID, targetID); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func listMessagesHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		limit, err := parseOptionalInt(c.Query("limit"), "limit 非法")
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		rawAfter := c.Query("afterSeq")
		rawBefore := c.Query("beforeSeq")
		if rawAfter != "" && rawBefore != "" {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "afterSeq 与 beforeSeq 不能同时传入"))
			return
		}
		var items []MessageView
		if rawAfter != "" {
			afterSeq, err := strconv.ParseInt(rawAfter, 10, 64)
			if err != nil || afterSeq < 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "afterSeq 非法"))
				return
			}
			items, err = svc.Sync(c.Request.Context(), me, convID, afterSeq, limit)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
		} else {
			var beforeSeq int64
			if rawBefore != "" {
				beforeSeq, err = strconv.ParseInt(rawBefore, 10, 64)
				if err != nil || beforeSeq < 0 {
					apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "beforeSeq 非法"))
					return
				}
			}
			items, err = svc.History(c.Request.Context(), me, convID, beforeSeq, limit)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func sendMessageHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var in SendInput
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		msg, err := svc.Send(c.Request.Context(), me, convID, in)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, msg)
	}
}

type markReadRequest struct {
	Seq int64 `json:"seq"`
}

func markReadHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		convID, err := parsePositiveID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var req markReadRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		cur, err := svc.MarkRead(c.Request.Context(), me, convID, req.Seq)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"lastReadSeq": cur})
	}
}

func unreadTotalHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		n, err := svc.UnreadTotal(c.Request.Context(), me)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"count": n})
	}
}

func requireUser(c *gin.Context, userIDOf UserIDFunc) (int64, bool) {
	id, ok := userIDOf(c)
	if !ok || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "需要登录"))
		return 0, false
	}
	return id, true
}

func parsePositiveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "id 非法")
	}
	return id, nil
}

func parseOptionalInt(raw, errMsg string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "%s", errMsg)
	}
	return n, nil
}
