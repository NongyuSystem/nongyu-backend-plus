package post

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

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
	// 某用户的公开帖子（2026-12-14）。
	r.GET("/users/:id/posts", listPublicByAuthorHandler(svc))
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
	// 附件下载：后端流式代理 + 按「帖子可见或作者本人」鉴权（不再下发 MinIO 直链）。
	r.GET("/posts/attachments/*key", downloadAttachmentHandler(svc, userIDOf))
	// 类型配置快照：哪些类型可发、每类要哪些字段、中文名叫什么。
	//
	// 挂会话路由（与其它 posts 端点一致），不挂公开路由：
	// 它是发帖前才需要的配置，属于登录后的能力面，
	// 和浏览列表那种「未登录也能看」的读接口不是一类。
	//
	// 放在 POST /posts 之后、其它 /posts/:id 之前：
	// gin 里静态段优先于参数段匹配，所以不会与 /posts/:id 冲突。
	r.GET("/posts/type-rules", typeRulesHandler(svc))
	r.GET("/posts/me/received-summary", receivedSummaryHandler(svc, userIDOf))
	r.GET("/posts/me/interactions", receivedInteractionsHandler(svc, userIDOf))
	// 发起侧「我的互动」：我点赞/收藏的帖子、我发表的评论。
	r.GET("/posts/me/reactions", myReactionsHandler(svc, userIDOf))
	r.GET("/posts/me/comments", myCommentsHandler(svc, userIDOf))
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
	// 用户举报：帖子与评论分成两个端点；评论端点同样校验父帖归属。
	r.POST("/posts/:id/report", reportPostHandler(svc, userIDOf))
	r.POST("/posts/:id/replies/:replyId/report", reportCommentHandler(svc, userIDOf))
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

// RegisterReviewQueries 挂载两个「课程模块专用」的评价查询接口。
//
// 定位（维护者澄清）：**不是搜索接口，是课程模块的两个固定功能入口**。
// 用户在课程/教师上下文里点进去，参数由前端从该上下文带过来，
// 用户不能自己输入关键词。所以这里不提供 q/keyword 之类的检索参数，
// 也只做精确匹配——搜索的语义不属于这两个入口。
//
// 与 RegisterPublic 分开是因为**鉴权要求不同**：这两条需要会话
// （装配层挂在鉴权组上），而 /posts 是公开读。分成两个 Register 让
// 「哪些要登录」在装配层一眼可见，而不是读 handler 内部才知道。
//
//	GET /posts/reviews/teacher?teacherName=王老师
//	GET /posts/reviews/teacher-course?teacherName=王老师&courseName=高等数学
//
// ## 路径为什么是 /posts/reviews/*（曾经误以为会冲突）
//
// 早先注释写「gin 的路由树不允许 /posts/:id 与 /posts/reviews/teacher
// 在同一层共存，启动即 panic」，于是改用了 /post-reviews/* 独立前缀。
//
// 这件事是错的：在 gin v1.11.0 上实测（完整注册了 /posts、/posts/:id、
// /posts/type-rules、/posts/:id/replies 等全部路由后再加这两条），
// **完全可以共存且静态段优先匹配**：
//
//	/posts/123              -> byid:123
//	/posts/type-rules       -> type-rules
//	/posts/reviews/teacher  -> 静态段，命中 teacher
//
// 现在把路径改回 /posts/reviews/* 让 URL 语义回归「帖子域的评价查询」，
// 与 /posts/type-rules 这种同为「静态段挂在 /posts 下」的端点一致。
func RegisterReviewQueries(r gin.IRouter, svc *Service, userIDOf UserIDFunc) {
	if userIDOf == nil {
		userIDOf = func(*gin.Context) (int64, bool) { return 0, false }
	}
	r.GET("/posts/reviews/teacher", teacherReviewsHandler(svc, userIDOf))
	r.GET("/posts/reviews/teacher-course", teacherCourseReviewsHandler(svc, userIDOf))
}

// reviewListResponse 与普通列表同形状（items + next），
// 但额外带上查询条件回显：客户端翻页时要把条件原样带上，
// 回显能让它确认「我这次查的确实是这个老师」。
type reviewListResponse struct {
	Items []publicView `json:"items"`
	Next  string       `json:"next,omitempty"`
	// Query 回显本次实际使用的过滤条件（已 trim）。
	Query map[string]string `json:"query"`
}

func teacherReviewsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 需要会话：fail-closed 取用户（不依赖中间件一定生效）。
		if _, ok := userIDOf(c); !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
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
		name := c.Query("teacherName")
		res, err := svc.TeacherReviews(c.Request.Context(), name, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		writeReviewList(c, res, map[string]string{"teacherName": strings.TrimSpace(name)})
	}
}

func teacherCourseReviewsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := userIDOf(c); !ok {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份"))
			return
		}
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
		teacher := c.Query("teacherName")
		course := c.Query("courseName")
		res, err := svc.TeacherCourseReviews(c.Request.Context(), teacher, course, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		writeReviewList(c, res, map[string]string{
			"teacherName": strings.TrimSpace(teacher),
			"courseName":  strings.TrimSpace(course),
		})
	}
}

func writeReviewList(c *gin.Context, res ListResult, query map[string]string) {
	out := reviewListResponse{
		Items: make([]publicView, 0, len(res.Items)),
		Query: query,
	}
	for _, p := range res.Items {
		out.Items = append(out.Items, toPublic(p, 0))
	}
	if res.Next != nil {
		out.Next = encodeCursor(*res.Next)
	}
	c.JSON(http.StatusOK, out)
}

// ---------- 响应体 / 视图转换已移 to view.go ----------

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

// listPublicByAuthorHandler 是 GET /users/:id/posts：看某位用户的公开帖子。
//
// 只返回 published 且**非匿名**的帖子（匿名帖对外不展示作者，
// 不能出现在「某人的帖子」里）。与 /posts?mine=true（我的帖子）不同：
// 那个含待审/已拒与匿名帖，只有作者本人能看。
func listPublicByAuthorHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		authorID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || authorID <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "用户 id 非法"))
			return
		}
		limit, err := parseLimit(c.Query("limit"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var board Board
		if raw := c.Query("board"); raw != "" {
			b, verr := ValidateBoard(raw)
			if verr != nil {
				apperr.WriteGin(c, verr)
				return
			}
			board = b
		}
		after, err := decodeCursor(c.Query("cursor"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}

		res, err := svc.ListPublicByAuthor(c.Request.Context(), authorID, board, after, limit)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		out := listResponse{Items: make([]publicView, 0, len(res.Items))}
		for _, p := range res.Items {
			out.Items = append(out.Items, toPublic(p, 0))
		}
		if res.Next != nil {
			out.Next = encodeCursor(*res.Next)
		}
		c.JSON(http.StatusOK, out)
	}
}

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
			rv := replyView{
				ID: r.ID, PostID: r.PostID, Body: r.Body, PublishedAt: r.PublishedAt,
				ParentReplyID: r.ParentReplyID,
			}
			// 点赞数与「我是否赞过」都逐请求现算：点赞是高频变化量，
			// 缓存它带来的不一致比省下的查询更贵（与帖子本体同一口径）。
			rv.LikeCount, _ = svc.ReactionCounts(c.Request.Context(), TargetComment, r.ID)
			if viewerID > 0 {
				rv.LikedByMe = svc.ReactionStateOf(c.Request.Context(), TargetComment, r.ID, viewerID).LikedByMe
				// 作者本人认出自己的评论（其它读者恒 false，匿名口径不变）。
				rv.IsMine = r.AuthorID == viewerID
			}
			replies = append(replies, rv)
		}
		c.JSON(http.StatusOK, gin.H{"data": v, "replies": replies})
	}
}

// ---------- 会话侧 ----------

func createHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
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
		})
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
		apperr.WithUser(c, userIDOf, func(uid int64) {
			// 归属来自已认证会话，交给 Service.Upload 登记 owner（修复「引用他人对象
			// key 再删自己帖子清掉他人附件」的越权破坏）。
			res, err := svc.Upload(c.Request.Context(), c.Request, uid)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusCreated, res)
		})
	}
}

// downloadAttachmentHandler 下发帖子附件：走**后端流式代理**，按「帖子对当前用户
// 可见，或当前用户是作者」鉴权。
//
// 路径参数 *key 是对象 key（例如 /posts/attachments/posts/2026/12/<uuid>.png，
// gin 通配参数带前导斜杠，这里去掉后再交给 Service）。
// 鉴权失败/对象不存在统一 404，不泄露 key 是否存在；不再下发 MinIO 预签名直链。
func downloadAttachmentHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		viewerID, ok := userIDOf(c)
		if !ok || viewerID <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "需要登录"))
			return
		}
		key := strings.TrimPrefix(c.Param("key"), "/")
		rc, ct, err := svc.OpenAttachment(c.Request.Context(), viewerID, key)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer func() { _ = rc.Close() }()

		c.Header("Content-Type", ct)
		c.Header("X-Content-Type-Options", "nosniff")
		// 帖子附件有可见性语义：只允许私有缓存，不进共享缓存。
		c.Header("Cache-Control", "private, max-age=300")
		c.Status(http.StatusOK)
		if _, err := io.Copy(c.Writer, rc); err != nil {
			_ = c.Error(err)
		}
	}
}

// clickHandler 记录一次帖子点击（含防刷去重）。
func clickHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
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
		})
	}
}

func replyHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			id, err := parseID(c.Param("id"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			var in struct {
				Body          string `json:"body"`
				ParentReplyID int64  `json:"parentReplyId"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
				return
			}
			r, err := svc.AddReply(c.Request.Context(), uid, id, in.ParentReplyID, in.Body)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusCreated, gin.H{"data": replyView{
				ID: r.ID, PostID: r.PostID, Body: r.Body, PublishedAt: r.PublishedAt,
				ParentReplyID: r.ParentReplyID, IsMine: true,
			}})
		})
	}
}

// reactHandler 处理对帖子的点赞/收藏。
func reactHandler(svc *Service, userIDOf UserIDFunc, kind string, add bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			id, err := parseID(c.Param("id"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			anonymous := false
			if add && c.Request != nil && c.Request.Body != nil && c.Request.ContentLength != 0 {
				var body struct {
					Anonymous bool `json:"anonymous"`
				}
				if err := c.ShouldBindJSON(&body); err == nil {
					anonymous = body.Anonymous
				}
			}
			if err := svc.ReactWithOptions(c.Request.Context(), uid, string(TargetPost), id, kind, add, anonymous); err != nil {
				apperr.WriteGin(c, err)
				return
			}
			// 回传最新计数与自己的反应状态：计数取 post_reactions 实时聚合，
			// 与 GET /posts/:id 的 likeCount/favoriteCount 同一口径（不读缓存）。
			likes, favorites := svc.ReactionCounts(c.Request.Context(), TargetPost, id)
			st := svc.ReactionStateOf(c.Request.Context(), TargetPost, id, uid)
			c.JSON(http.StatusOK, reactionResultView{
				Status: "ok", LikeCount: likes, FavoriteCount: favorites,
				LikedByMe: st.LikedByMe, FavoritedByMe: st.FavoritedByMe,
			})
		})
	}
}

// reactCommentHandler 处理对留言的点赞（Spec 只要求留言点赞，没有收藏）。
//
// 安全：这是嵌套资源 /posts/:id/replies/:replyId/like，父资源 :id 必须参与校验。
// 旧实现只用 replyId 全局查靶子，任意 :id 都能对全站留言点赞（越权 IDOR）。
// 现在把 postID 一并交给 Service.ReactOnComment 校验 r.PostID == :id。
func reactCommentHandler(svc *Service, userIDOf UserIDFunc, add bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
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
			likes, _ := svc.ReactionCounts(c.Request.Context(), TargetComment, replyID)
			st := svc.ReactionStateOf(c.Request.Context(), TargetComment, replyID, uid)
			c.JSON(http.StatusOK, commentReactionResultView{
				Status: "ok", LikeCount: likes, LikedByMe: st.LikedByMe,
			})
		})
	}
}

func patchHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			id, err := parseID(c.Param("id"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			var in updateRequest
			if err := c.ShouldBindJSON(&in); err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
				return
			}
			p, err := svc.Update(c.Request.Context(), uid, id, in.toUpdateInput())
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"data": toPublic(p, uid)})
		})
	}
}

// deleteReplyHandler 删除自己的评论。
//
// 父帖 id (:id) 与评论 id (:replyId) 都参与校验，
// 防止调用方拿 A 帖的 id 去删 B 帖下的评论。
func deleteReplyHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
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
		})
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
		var in updateRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
			return
		}
		p, err := svc.AdminUpdate(c.Request.Context(), id, in.toUpdateInput())
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": toAdmin(p)})
	}
}

func deleteHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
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
		})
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
//
// 驳回时可带 `{"reason": "..."}`（2026-12-15 新增）：这段文字会写进
// moderation_reason，作者在「我的帖子」里能看到，从而知道为什么被拒。
// 放行时忽略 reason——放行不需要解释，且会覆盖历史命中原因。
//
// 请求体是可选的：不带 body 也照常工作（老客户端不受影响）。
func adminModerateHandler(svc *Service, approve bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := parseID(c.Param("id"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		var req moderateRequest
		// 空 body / 非法 JSON 都当作「没给理由」，不报错：
		// 驳回动作本身不该因为 body 写错而失败。
		_ = c.ShouldBindJSON(&req)

		p, err := svc.Moderate(c.Request.Context(), id, approve, req.Reason)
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
