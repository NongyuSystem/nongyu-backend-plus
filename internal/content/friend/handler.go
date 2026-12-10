package friend

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/pagination"
)

// UserIDFunc 从请求上下文取当前会话用户，由装配层注入（同 message.UserIDFunc）。
// 返回 false 表示没有有效会话，handler 一律 401（fail-closed）。
type UserIDFunc func(*gin.Context) (int64, bool)

// Register 挂载好友域端点（均需会话）：
//
//	POST   /friends/requests              发申请 {toUserId, message}
//	                                      → 201 {"data":view,"autoAccepted":false}
//	                                      对方已向我发过 pending 时直接建立好友：
//	                                      → 200 {"data":被同意的那条申请view,"autoAccepted":true}
//	GET    /friends/requests              ?direction=incoming|outgoing(必填)&status=pending&cursor&limit
//	POST   /friends/requests/:id/accept   同意
//	POST   /friends/requests/:id/reject   拒绝
//	DELETE /friends/requests/:id          撤回
//	GET    /friends                       好友列表
//	DELETE /friends/:userId               删好友
//	GET    /friends/blocks                黑名单
//	PUT    /friends/blocks/:userId        拉黑（幂等）
//	DELETE /friends/blocks/:userId        取消拉黑（幂等）
//
// 路由按 HTTP method 分树；同一 method 下静态段（requests / blocks）与参数段
// （:userId）并存，gin 对静态段优先匹配，已由测试确认不 panic 且命中正确。
// 注意 DELETE /friends/requests 本身（无 id）会落到 /friends/:userId 并因
// userId=requests 非数字而得到 400，而不是 404。
func Register(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	if userIDOf == nil {
		panic("friend: Register 需要 userIDOf")
	}
	g := r.Group("/friends")
	g.POST("/requests", withUser(userIDOf, sendHandler(svc)))
	g.GET("/requests", withUser(userIDOf, listRequestsHandler(svc)))
	g.POST("/requests/:id/accept", withUser(userIDOf, requestActionHandler(svc.AcceptRequest)))
	g.POST("/requests/:id/reject", withUser(userIDOf, requestActionHandler(svc.RejectRequest)))
	g.DELETE("/requests/:id", withUser(userIDOf, requestActionHandler(svc.CancelRequest)))
	g.GET("", withUser(userIDOf, listFriendsHandler(svc)))
	g.DELETE("/:userId", withUser(userIDOf, removeFriendHandler(svc)))
	g.GET("/blocks", withUser(userIDOf, listBlocksHandler(svc)))
	g.PUT("/blocks/:userId", withUser(userIDOf, blockHandler(svc, true)))
	g.DELETE("/blocks/:userId", withUser(userIDOf, blockHandler(svc, false)))
}

type userHandler func(c *gin.Context, me int64)

// withUser 取当前会话用户，取不到写 401。
func withUser(userIDOf UserIDFunc, h userHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := userIDOf(c)
		if !ok || id <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "需要登录"))
			return
		}
		h(c, id)
	}
}

// ---------- 视图（只含关系字段；用户画像由客户端另查） ----------

type requestView struct {
	ID         int64     `json:"id"`
	FromUserID int64     `json:"fromUserId"`
	ToUserID   int64     `json:"toUserId"`
	Message    string    `json:"message"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

func toRequestView(r *Request) requestView {
	return requestView{ID: r.ID, FromUserID: r.FromUserID, ToUserID: r.ToUserID, Message: r.Message,
		Status: string(r.Status), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

type friendView struct {
	UserID    int64     `json:"userId"`
	CreatedAt time.Time `json:"createdAt"`
}

type listResponse[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next,omitempty"`
}

// ---------- handlers ----------

type sendBody struct {
	ToUserID int64  `json:"toUserId"`
	Message  string `json:"message"`
}

func sendHandler(svc *Service) userHandler {
	return func(c *gin.Context, me int64) {
		var in sendBody
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		res, err := svc.SendRequest(c.Request.Context(), me, in.ToUserID, in.Message)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		status := http.StatusCreated
		if res.AutoAccepted {
			status = http.StatusOK
		}
		c.JSON(status, gin.H{"data": toRequestView(res.Request), "autoAccepted": res.AutoAccepted})
	}
}

func listRequestsHandler(svc *Service) userHandler {
	return func(c *gin.Context, me int64) {
		dir := Direction(c.Query("direction"))
		pendingOnly := false
		switch c.Query("status") {
		case "":
		case "pending":
			pendingOnly = true
		default:
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "status 只支持 pending"))
			return
		}
		after, limit, ok := pageParams(c)
		if !ok {
			return
		}
		res, err := svc.ListRequests(c.Request.Context(), me, dir, pendingOnly, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := listResponse[requestView]{Items: make([]requestView, 0, len(res.Items))}
		for _, r := range res.Items {
			out.Items = append(out.Items, toRequestView(r))
		}
		out.Next = encodeNext(res.Next)
		c.JSON(http.StatusOK, out)
	}
}

func requestActionHandler(act func(ctx context.Context, me, id int64) (*Request, error)) userHandler {
	return func(c *gin.Context, me int64) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		r, err := act(c.Request.Context(), me, id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": toRequestView(r)})
	}
}

func listFriendsHandler(svc *Service) userHandler {
	return func(c *gin.Context, me int64) {
		after, limit, ok := pageParams(c)
		if !ok {
			return
		}
		res, err := svc.ListFriends(c.Request.Context(), me, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := listResponse[friendView]{Items: make([]friendView, 0, len(res.Items))}
		for _, f := range res.Items {
			out.Items = append(out.Items, friendView{UserID: f.FriendID, CreatedAt: f.CreatedAt})
		}
		out.Next = encodeNext(res.Next)
		c.JSON(http.StatusOK, out)
	}
}

func removeFriendHandler(svc *Service) userHandler {
	return func(c *gin.Context, me int64) {
		other, err := parseID(c.Param("userId"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.RemoveFriend(c.Request.Context(), me, other); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func listBlocksHandler(svc *Service) userHandler {
	return func(c *gin.Context, me int64) {
		after, limit, ok := pageParams(c)
		if !ok {
			return
		}
		res, err := svc.ListBlocks(c.Request.Context(), me, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := listResponse[friendView]{Items: make([]friendView, 0, len(res.Items))}
		for _, b := range res.Items {
			out.Items = append(out.Items, friendView{UserID: b.BlockedID, CreatedAt: b.CreatedAt})
		}
		out.Next = encodeNext(res.Next)
		c.JSON(http.StatusOK, out)
	}
}

func blockHandler(svc *Service, block bool) userHandler {
	return func(c *gin.Context, me int64) {
		target, err := parseID(c.Param("userId"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if block {
			err = svc.Block(c.Request.Context(), me, target)
		} else {
			err = svc.Unblock(c.Request.Context(), me, target)
		}
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// ---------- 工具 ----------

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "id 非法")
	}
	return id, nil
}

// pageParams 解析 cursor / limit；失败时已写响应并返回 ok=false。
func pageParams(c *gin.Context) (PageCursor, int, bool) {
	cur, okc := pagination.Decode(c.Query("cursor"))
	if !okc {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析"))
		return PageCursor{}, 0, false
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "limit 非法"))
			return PageCursor{}, 0, false
		}
		limit = n
	}
	return PageCursor{CreatedAt: cur.Time, ID: cur.ID}, limit, true
}

// encodeNext 用全仓共享的纳秒精度游标编码（避免 PG 微秒精度下同毫秒漏条）。
func encodeNext(n *PageCursor) string {
	if n == nil {
		return ""
	}
	return pagination.Encode(pagination.Cursor{Time: n.CreatedAt, ID: n.ID})
}
