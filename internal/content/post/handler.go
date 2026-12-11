package post

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/pagination"
)

// UserIDFunc 从请求上下文取当前会话用户（由装配层注入）。
//
// 业务域不 import server：内容域若反向依赖框架适配层，就违反
// README 架构约束第 1、2 条。与 announcement / message 同一手法。
type UserIDFunc func(c *gin.Context) (int64, bool)

// RegisterPublic 挂载读者侧两条只读路由（公开读）。
func RegisterPublic(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	if userIDOf == nil {
		userIDOf = func(*gin.Context) (int64, bool) { return 0, false }
	}
	r.GET("/posts", listHandler(svc, userIDOf))
	r.GET("/posts/:id", getHandler(svc, userIDOf))
}

// RegisterSession 挂载需要会话的写路由。
//
// **必须挂在已套鉴权的路由组上**：本包不重复做鉴权，只做「取当前用户 →
// 业务 → 映射状态码」。取不到用户时 fail-closed 401（双保险）。
func RegisterSession(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	if userIDOf == nil {
		userIDOf = func(*gin.Context) (int64, bool) { return 0, false }
	}
	r.POST("/posts", createHandler(svc, userIDOf))
	r.POST("/posts/attachments", uploadHandler(svc, userIDOf))
	// 类型配置快照：哪些类型可发、每类要哪些字段、中文名叫什么。
	//
	// 挂会话路由（与其它 posts 端点一致），不挂公开路由：
	// 它是发帖前才需要的配置，属于登录后的能力面，
	// 和浏览列表那种「未登录也能看」的读接口不是一类。
	//
	// 放在 POST /posts 之后、其它 /posts/:id 之前：
	// gin 里静态段优先于参数段匹配，所以不会与 /posts/:id 冲突。
	r.GET("/posts/type-rules", typeRulesHandler(svc))
	r.POST("/posts/:id/click", clickHandler(svc, userIDOf))
	r.POST("/posts/:id/replies", replyHandler(svc, userIDOf))
	r.POST("/posts/:id/like", reactHandler(svc, userIDOf, "like", true))
	r.DELETE("/posts/:id/like", reactHandler(svc, userIDOf, "like", false))
	r.POST("/posts/:id/favorite", reactHandler(svc, userIDOf, "favorite", true))
	r.DELETE("/posts/:id/favorite", reactHandler(svc, userIDOf, "favorite", false))
	r.POST("/posts/:id/replies/:replyId/like", reactCommentHandler(svc, userIDOf, true))
	r.DELETE("/posts/:id/replies/:replyId/like", reactCommentHandler(svc, userIDOf, false))
	// 删评论：嵌套资源，父帖 id 必填（防止跨帖删别人的评论）。
	r.DELETE("/posts/:id/replies/:replyId", deleteReplyHandler(svc, userIDOf))
	r.PATCH("/posts/:id", patchHandler(svc, userIDOf))
	r.DELETE("/posts/:id", deleteHandler(svc, userIDOf))
}

// RegisterAdmin 挂载管理端两条路由（装配层负责 admin scope + 角色门槛）。
func RegisterAdmin(r gin.IRouter, svc *Service) {
	r.GET("/admin/posts", adminListHandler(svc))
	// 管理端单帖详情：处理举报/申诉时必须能看单条（列表不够）。
	// 它带真实作者（adminView），而读者侧详情不带——这正是两个入口分开的理由。
	r.GET("/admin/posts/:id", adminGetHandler(svc))
	r.PATCH("/admin/posts/:id", adminUpdateHandler(svc))
	r.DELETE("/admin/posts/:id", adminDeleteHandler(svc))
	// 审核放行/拒绝：把机器判定为待审的帖子转成 published 或 rejected。
	//
	// 用 POST + 动词子路径而不是 PATCH 状态字段：审核是**动作**不是编辑，
	// 路径里写清 approve 让审计日志与权限边界都更直观。
	r.POST("/admin/posts/:id/approve", adminModerateHandler(svc, true))
	r.POST("/admin/posts/:id/reject", adminModerateHandler(svc, false))
}

// ---------- 响应体（camelCase）----------

// publicView 是读者侧看到的帖子形状。
//
// **不含 authorId**：帖子对读者匿名（User Story 18）。作者本人靠 isMine 识别。
type publicView struct {
	ID            int64      `json:"id"`
	Board         string     `json:"board"`
	Title         string     `json:"title"`
	Body          string     `json:"body"`
	Attachments   []string   `json:"attachments,omitempty"`
	AttachmentURL []string   `json:"attachmentUrls,omitempty"`
	PublishedAt   time.Time  `json:"publishedAt"`
	EditedAt      *time.Time `json:"editedAt"`
	IsMine        bool       `json:"isMine"`
	// Anonymous 告诉客户端这条帖子是匿名发布的，展示作者时应显示
	// 「匿名用户」而不是昵称。作者本人与管理员仍可据此知道真相。
	Anonymous bool `json:"anonymous"`
	// Status 是帖子状态：published / pending / rejected。
	//
	// 客户端据此决定是否显示「审核中」标记。公开列表只会出现 published，
	// 所以这个字段主要对「我的帖子」有意义——作者要能看出
	// 自己哪条还没通过审核，而不是以为帖子丢了。
	Status string `json:"status"`
	// ModerationReason 是机器审核命中的说明（给作者看）。
	// 只在作者自己的列表里有值，公开列表恒为空串（省略）。
	ModerationReason string `json:"moderationReason,omitempty"`
	// 反应状态：**只有登录用户**看到自己的；匿名读者恒 false。
	// 这两个字段不进列表响应（列表不逐条查反应，成本高且用途低）。
	LikedByMe     bool `json:"likedByMe"`
	FavoritedByMe bool `json:"favoritedByMe"`
	// 互动计数（不透出内部热度分 hotScore）。
	ClickCount    int `json:"clickCount"`
	LikeCount     int `json:"likeCount"`
	FavoriteCount int `json:"favoriteCount"`
	ReplyCount    int `json:"replyCount"`
	// Detail 是结构化字段（如教师评价的 teacherName/courseName/rating）。
	// 空对象省略，避免非评价贴被塞一个 "detail":{} 噪音字段。
	Detail map[string]any `json:"detail,omitempty"`
}

// adminView 多带真实作者（管理端处理问题时需要，且该读取记审计）。
type adminView struct {
	publicView
	AuthorID int64 `json:"authorId"`
}

type replyView struct {
	ID          int64     `json:"id"`
	PostID      int64     `json:"postId"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"publishedAt"`
	// 留言作者**不下发**（匿名），但「我是否赞过这条留言」要下发，
	// 否则前端无法把点赞按钮画成已选中态。
	LikedByMe bool `json:"likedByMe"`
}

func toPublic(p *Post, viewerID int64) publicView {
	return publicView{
		ID: p.ID, Board: string(p.Board), Title: p.Title, Body: p.Body,
		Attachments: p.Attachments, PublishedAt: p.PublishedAt,
		EditedAt: p.EditedAt,
		// isMine 只在有会话时可能为真；匿名读者恒 false。
		IsMine:    viewerID > 0 && p.AuthorID == viewerID,
		Anonymous: p.Anonymous,
		// 状态默认 published：历史数据与未设状态的路径都按已发布处理，
		// 避免客户端收到空串后不知道该怎么显示。
		Status:           statusOrPublished(p.Status),
		ModerationReason: p.ModerationReason,
		ClickCount:       p.ClickCount,
		LikeCount:        p.LikeCount,
		FavoriteCount:    p.FavoriteCount,
		ReplyCount:       p.ReplyCount,
		Detail:           p.Detail,
	}
}

func toAdmin(p *Post) adminView {
	return adminView{publicView: toPublic(p, 0), AuthorID: p.AuthorID}
}

// statusOrPublished 把空状态补成 published。
//
// 与 store.statusOrDefault 同一语义，但这里是**展示层**：
// 客户端不该收到空串状态（它不知道怎么显示）。两处都做是因为
// 数据可能来自不同路径（库、内存、测试构造）。
func statusOrPublished(s string) string {
	if s == "" {
		return StatusPublished
	}
	return s
}

type listResponse struct {
	Items []publicView `json:"items"`
	Next  string       `json:"next,omitempty"`
}

// typeRulesResponse 是类型配置快照的响应体。
//
// 用 {items:[...]} 而不是裸数组：与本仓其它列表端点一致，
// 将来要加 total / schemaVersion 这类顶层字段时不用改形状。
type typeRulesResponse struct {
	Items []TypeRule `json:"items"`
}

// typeRulesHandler 返回全部已启用类型及其字段规则（含中文映射）。
//
// 响应示例：
//
//	{"items":[{"code":"teacher_review","name":"教师评价","sortOrder":30,
//	           "fields":[{"field":"teacherName","valueType":"string",
//	                      "required":true,"label":"教师姓名"}]}]}
//
// 客户端据此渲染发帖表单（要哪些字段、中文叫什么、是否必填），
// 不需要把类型和规则硬编码在客户端里。
func typeRulesHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.ListTypeRules(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, fmt.Errorf("post: 读取类型规则失败: %w", err))
			return
		}
		c.JSON(http.StatusOK, typeRulesResponse{Items: items})
	}
}

// ---------- 读者侧 ----------

func listHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		sortOrder, ok := ParseSortOrder(c.Query("sort"))
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "sort 参数非法，仅支持 hot 或 latest"))
			return
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		// board 为空表示不过滤；非空必须是合法枚举。
		var board Board
		if raw := c.Query("board"); raw != "" {
			b, verr := ValidateBoard(raw)
			if verr != nil {
				apperr.WriteGin(c, verr)
				return
			}
			board = b
		}

		// mine 是**会话相关**的过滤（「我的帖子」）。
		//
		// /posts 本身是公开读端点，但 mine=true 必须有身份：
		//   - 未登录 → 401 而不是返回空列表。返回空会让客户端以为
		//     「我没有帖子」，而真实原因是没登录，属误导；
		//   - 打开 mine 时按时间倒序返回本人帖子，支持 board / 游标 / 分页。
		//
		// 只认 "true"/"1"/""（空）三种：其它值（如 "yes"）按未开启处理，
		// 不报错——query 参数写错不该让整个列表 500。
		viewerID, _ := userIDOf(c)
		mine := c.Query("mine") == "true" || c.Query("mine") == "1"
		if mine && viewerID <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "mine=true 需要已认证身份"))
			return
		}

		if !mine && sortOrder == SortHot {
			hotAfter, err := DecodeHotCursor(c.Query("cursor"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			res, err := svc.ListHot(c.Request.Context(), board, hotAfter, limit)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			out := listResponse{Items: make([]publicView, 0, len(res.Items))}
			for _, p := range res.Items {
				out.Items = append(out.Items, toPublic(p, viewerID))
			}
			if res.Next != nil {
				out.Next = EncodeHotCursor(*res.Next)
			}
			c.JSON(http.StatusOK, out)
			return
		}

		after, err := decodeCursor(c.Query("cursor"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var authorID int64
		if mine {
			authorID = viewerID
		}
		res, err := svc.List(c.Request.Context(), board, authorID, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := listResponse{Items: make([]publicView, 0, len(res.Items))}
		for _, p := range res.Items {
			out.Items = append(out.Items, toPublic(p, viewerID))
		}
		if res.Next != nil {
			out.Next = encodeCursor(*res.Next)
		}
		c.JSON(http.StatusOK, out)
	}
}

func getHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		d, err := svc.Get(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		viewerID, _ := userIDOf(c)
		v := toPublic(d.Post, viewerID)
		v.AttachmentURL = d.AttachmentURLs

		// 反应状态逐请求现算（不缓存）：点赞数是高频变化的量，
		// 缓存它带来的不一致比省下的查询更贵。
		if viewerID > 0 {
			st := svc.ReactionStateOf(c.Request.Context(), TargetPost, d.Post.ID, viewerID)
			v.LikedByMe = st.LikedByMe
			v.FavoritedByMe = st.FavoritedByMe
		}

		replies := make([]replyView, 0, len(d.Replies))
		for _, r := range d.Replies {
			rv := replyView{ID: r.ID, PostID: r.PostID, Body: r.Body, PublishedAt: r.PublishedAt}
			if viewerID > 0 {
				rv.LikedByMe = svc.ReactionStateOf(c.Request.Context(), TargetComment, r.ID, viewerID).LikedByMe
			}
			replies = append(replies, rv)
		}
		c.JSON(http.StatusOK, gin.H{"data": v, "replies": replies})
	}
}

// ---------- 会话侧 ----------

type createRequest struct {
	Board       string   `json:"board"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	Attachments []string `json:"attachments"`
	// Anonymous 为真时对外不展示作者。省略即 false（实名），
	// 与历史行为一致——老客户端不传这个字段也不受影响。
	Anonymous bool `json:"anonymous"`
	// Detail 是该类型的结构化字段（形状由规则表决定，服务端校验并剔除多余键）。
	Detail map[string]any `json:"detail"`
}

func createHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		var in createRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		p, err := svc.Create(c.Request.Context(), uid, CreateInput{
			Board: in.Board, Title: in.Title, Body: in.Body,
			Attachments: in.Attachments, Anonymous: in.Anonymous, Detail: in.Detail,
		})
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"data": toPublic(p, uid)})
	}
}

// uploadHandler 是附件上传（后端中转）的入口。
//
// 体积限制、内容嗅探、key 生成都在 service.Upload 里（它拿得到 repo/store）；
// handler 只负责「取会话用户 + 交出 *http.Request」。
//
// 为什么把整个 Request 交给 service 而不是先解析出 file：multipart 的解析
// 与体积上限是同一件事（MaxBytesReader 必须在解析之前包住 body），
// 拆成两半会让「谁负责包 body」变得模糊。
func uploadHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		// 归属来自已认证会话，交给 Service.Upload 登记 owner（修复「引用他人对象
		// key 再删自己帖子清掉他人附件」的越权破坏）。
		res, err := svc.Upload(c.Request.Context(), c.Request, uid)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, res)
	}
}

// clickHandler 记录一次帖子点击（含防刷去重）。
func clickHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		counted, err := svc.RecordClick(c.Request.Context(), id, uid)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"counted": counted})
	}
}

func replyHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var in struct {
			Body string `json:"body"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		r, err := svc.AddReply(c.Request.Context(), uid, id, in.Body)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"data": replyView{
			ID: r.ID, PostID: r.PostID, Body: r.Body, PublishedAt: r.PublishedAt,
		}})
	}
}

// reactHandler 处理对帖子的点赞/收藏。
func reactHandler(svc *Service, userIDOf UserIDFunc, kind string, add bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.React(c.Request.Context(), uid, string(TargetPost), id, kind, add); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// reactCommentHandler 处理对留言的点赞（Spec 只要求留言点赞，没有收藏）。
//
// 安全：这是嵌套资源 /posts/:id/replies/:replyId/like，父资源 :id 必须参与校验。
// 旧实现只用 replyId 全局查靶子，任意 :id 都能对全站留言点赞（越权 IDOR）。
// 现在把 postID 一并交给 Service.ReactOnComment 校验 r.PostID == :id。
func reactCommentHandler(svc *Service, userIDOf UserIDFunc, add bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		postID, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		replyID, err := parseID(c.Param("replyId"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.ReactOnComment(c.Request.Context(), uid, postID, replyID, string(ReactionLike), add); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func patchHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var in struct {
			Title       *string        `json:"title"`
			Body        *string        `json:"body"`
			Attachments *[]string      `json:"attachments"`
			Detail      map[string]any `json:"detail"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		p, err := svc.Update(c.Request.Context(), uid, id, UpdateInput{
			Title: in.Title, Body: in.Body, Attachments: in.Attachments,
			Detail: in.Detail,
		})
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": toPublic(p, uid)})
	}
}

// deleteReplyHandler 删除自己的评论。
//
// 父帖 id (:id) 与评论 id (:replyId) 都参与校验，
// 防止调用方拿 A 帖的 id 去删 B 帖下的评论。
func deleteReplyHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		postID, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		replyID, err := parseID(c.Param("replyId"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.DeleteReply(c.Request.Context(), uid, postID, replyID); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// adminUpdateHandler 是管理端编辑：可越过作者身份与编辑窗口限制。
//
// 与用户端 updateHandler 分开：用户端传 uid 进去做作者校验，
// 这里**不传任何身份**——管理员的身份已由 adminGroup 保证，
// 把 uid 传进来反而会让 AdminUpdate 退化成普通 Update。
func adminUpdateHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var in struct {
			Title       *string        `json:"title"`
			Body        *string        `json:"body"`
			Attachments *[]string      `json:"attachments"`
			Detail      map[string]any `json:"detail"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		p, err := svc.AdminUpdate(c.Request.Context(), id, UpdateInput{
			Title: in.Title, Body: in.Body, Attachments: in.Attachments, Detail: in.Detail,
		})
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": toAdmin(p)})
	}
}

func deleteHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.Delete(c.Request.Context(), uid, id); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// ---------- 管理端 ----------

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
		// 管理端走 AdminList（跨板块）：与读者侧分开入口，避免
		// 「误传零值 board 变成看全部」这类静默越权。
		//
		// status 可选：不传看全量，传 pending 就只看待审帖。
		res, err := svc.AdminList(c.Request.Context(), after, limit, c.Query("status"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items := make([]adminView, 0, len(res.Items))
		for _, p := range res.Items {
			items = append(items, toAdmin(p))
		}
		out := gin.H{"items": items}
		if res.Next != nil {
			out["next"] = encodeCursor(*res.Next)
		}
		c.JSON(http.StatusOK, out)
	}
}

// adminGetHandler 是管理端单帖详情（含真实作者、含已软删状态）。
func adminGetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		// 用 FindPost 而不是 Get：管理端要看得到已软删的帖子
		//（否则「为什么这条被删了」无从排查）。
		p, err := svc.FindPost(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		v := toAdmin(p)
		// 已软删的帖子也回 200，并在响应里带 deletedAt，
		// 由管理端 UI 自己决定怎么标红——用 404 会让人以为「记录不存在」。
		c.JSON(http.StatusOK, gin.H{"data": v, "deletedAt": p.DeletedAt})
	}
}

func adminDeleteHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if err := svc.AdminDelete(c.Request.Context(), id); err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// ---------- 工具 ----------

// adminModerateHandler 审核放行（approve=true）或拒绝（approve=false）。
//
// 返回审核后的完整 adminView：管理端放行后通常要立刻看结果确认，
// 少一次往返。adminView 带真实作者，符合「管理端可见」的边界。
func adminModerateHandler(svc *Service, approve bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		p, err := svc.Moderate(c.Request.Context(), id, approve)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, toAdmin(p))
	}
}

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "id 非法")
	}
	return id, nil
}

func parseLimit(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "limit 非法")
	}
	return n, nil
}

// encodeCursor/decodeCursor 转调全仓共享实现（internal/pagination）。
//
// 游标的精度与格式判据只有一份：三个域此前各写一份，修精度 bug 要改三处。
func encodeCursor(c PageCursor) string {
	return pagination.Encode(pagination.Cursor{Time: c.PublishedAt, ID: c.ID})
}

func decodeCursor(raw string) (PageCursor, error) {
	c, ok := pagination.Decode(raw)
	if !ok {
		return PageCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	return PageCursor{PublishedAt: c.Time, ID: c.ID}, nil
}

// 编译期确认：io 与 errors 都被用到（避免 import 冗余告警）。
var _ = io.Discard
