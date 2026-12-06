package message

// 消息域的**管理端**：跨用户查看 + 管理员发通知。
//
// 与用户端 Register 的三点区别：
//  1. 查询**不受「只返回本人」限制**——这是管理员排障的核心需求，
//     但它走独立方法 AdminList，绝不给用户端的 List 加开关（见 repo.go 的说明）；
//  2. 发送走通知通道（UpsertNotification），不是内部信——管理员的公告性消息
//     天然是「通知」，按幂等键合并，重复发不会刷屏；
//  3. 全部挂在 adminGroup 上，鉴权由装配层保证。

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/server"
)

// RegisterAdmin 挂载消息域管理端点。
//
//	GET  /admin/messages                     跨用户查消息（可按收件人/类型筛）
//	POST /admin/messages/notify              管理员发通知（单人或按名单）
func RegisterAdmin(r gin.IRouter, svc *Service) {
	r.GET("/admin/messages", adminListHandler(svc))
	r.POST("/admin/messages/notify", adminNotifyHandler(svc))
}

func adminListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var recipientID int64
		if raw := c.Query("recipientId"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v <= 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "recipientId 不合法"))
				return
			}
			recipientID = v
		}
		kind := Kind(c.Query("kind"))
		var after PageCursor
		if raw := c.Query("cursor"); raw != "" {
			pc, err := decodeCursor(raw)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			after = pc
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}

		rows, err := svc.AdminList(c.Request.Context(), recipientID, kind, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items := make([]messageView, 0, len(rows))
		for _, m := range rows {
			items = append(items, toView(m))
		}
		out := gin.H{"items": items}
		// 游标语义与用户端一致：把本次最后一行作为下一页起点。
		if len(rows) > 0 && len(rows) >= normalizeLimit(limit) {
			out["next"] = encodeCursor(PageCursor{
				CreatedAt: rows[len(rows)-1].CreatedAt,
				ID:        rows[len(rows)-1].ID,
			})
		}
		c.JSON(http.StatusOK, out)
	}
}

// notifyRequest 是管理员发通知的入参。
//
// RecipientIDs 为空表示「发给自己」是**没有意义**的，所以必填；
// 一次最多 TodoMaxRecipients 人，防止误传全表 id 造成批量写放大。
type notifyRequest struct {
	Title        string  `json:"title"`
	Body         string  `json:"body"`
	RecipientIDs []int64 `json:"recipientIds"`
	// SourceObjectID 是幂等键的一部分：同一个人 + 同一 sourceObjectId
	// 只会合并成一条通知，重复发不会刷屏。
	SourceObjectID string `json:"sourceObjectId"`
}

// TodoMaxRecipients 是一次最多发送的人数。
const TodoMaxRecipients = 500

func adminNotifyHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in notifyRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON：%v", err))
			return
		}
		if len(in.RecipientIDs) == 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "recipientIds 不能为空"))
			return
		}
		if len(in.RecipientIDs) > TodoMaxRecipients {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed,
				"一次最多发送给 %d 人", TodoMaxRecipients))
			return
		}
		// 操作者只从会话取，用于 sourceDomain 归属与审计。
		operator := "0"
		if uid, ok := server.CurrentUserID(c); ok {
			operator = strconv.FormatInt(uid, 10)
		}
		failed, err := svc.AdminNotify(c.Request.Context(), AdminNotifyInput{
			Title:          in.Title,
			Body:           in.Body,
			RecipientIDs:   in.RecipientIDs,
			SourceDomain:   "admin",
			SourceObjectID: in.SourceObjectID,
			Operator:       operator,
		})
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":     true,
			"sent":   len(in.RecipientIDs) - len(failed),
			"failed": failed,
		})
	}
}
