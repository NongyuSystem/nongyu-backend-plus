package post

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/pagination"
)

// ---------- 仓储层行结构 ----------

// MyPostSummaryRow 是「我互动过的帖子」在仓储层的摘要字段（含计数）。
// 发起侧两个端点共用同一份帖子摘要，避免两处列序/口径漂移。
type MyPostSummaryRow struct {
	ID            int64
	Title         string
	Board         Board
	Attachments   []string
	LikeCount     int
	FavoriteCount int
	ReplyCount    int
	ClickCount    int
}

// MyReactionRow 是仓储层返回的一条「我点赞/收藏的帖子」明细行。
type MyReactionRow struct {
	ID        int64
	Kind      ReactionKind
	CreatedAt time.Time
	Post      MyPostSummaryRow
}

// MyCommentRow 是仓储层返回的一条「我发表的评论」明细行。
type MyCommentRow struct {
	ID            int64
	PostID        int64
	ParentReplyID int64
	Body          string
	PublishedAt   time.Time
	LikeCount     int
	LikedByMe     bool
	Post          MyPostSummaryRow
}

// ---------- 对外响应视图（camelCase，无 Result 信封） ----------

// MyInteractionPostView 是被互动帖子摘要（两个发起侧端点共用）。
type MyInteractionPostView struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	Board         string `json:"board"`
	CoverURL      string `json:"coverUrl"`
	LikeCount     int    `json:"likeCount"`
	FavoriteCount int    `json:"favoriteCount"`
	ReplyCount    int    `json:"replyCount"`
	ClickCount    int    `json:"clickCount"`
}

// MyReactionsListView 是 GET /posts/me/reactions 的响应结构。
type MyReactionsListView struct {
	Items []MyReactionItemView `json:"items"`
	Next  string               `json:"next,omitempty"`
}

// MyReactionItemView 是我发起的一条点赞/收藏明细。
type MyReactionItemView struct {
	ID        int64                 `json:"id"`
	Type      string                `json:"type"`
	CreatedAt time.Time             `json:"createdAt"`
	Post      MyInteractionPostView `json:"post"`
}

// MyCommentsListView 是 GET /posts/me/comments 的响应结构。
type MyCommentsListView struct {
	Items []MyCommentItemView `json:"items"`
	Next  string              `json:"next,omitempty"`
}

// MyCommentItemView 是我发表的一条评论明细。
type MyCommentItemView struct {
	ID            int64                 `json:"id"`
	PostID        int64                 `json:"postId"`
	ParentReplyID int64                 `json:"parentReplyId"`
	Body          string                `json:"body"`
	PublishedAt   time.Time             `json:"publishedAt"`
	LikeCount     int                   `json:"likeCount"`
	LikedByMe     bool                  `json:"likedByMe"`
	IsMine        bool                  `json:"isMine"`
	Post          MyInteractionPostView `json:"post"`
}

// ---------- Service 方法 ----------

// parseMyReactionFilter 解析 type 参数：空串与 all 表示不过滤，其余必须是 like / favorite。
func parseMyReactionFilter(filterType string) (ReactionKind, error) {
	switch strings.TrimSpace(filterType) {
	case "", "all":
		return "", nil
	case string(ReactionLike):
		return ReactionLike, nil
	case string(ReactionFavorite):
		return ReactionFavorite, nil
	default:
		return "", apperr.Errorf(apperr.CodeValidationFailed, "type 参数非法，仅支持 like / favorite / all")
	}
}

func clampMyInteractionsLimit(limit int) int {
	if limit <= 0 {
		return DefaultPageSize
	}
	if limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

// myPostView 把帖子摘要行转成响应视图；coverUrl 与 interactions.go 同口径：
// 后端相对路径，由客户端拼 BASE_URL 并带 Bearer 访问下载端点。
func (s *Service) myPostView(p MyPostSummaryRow) MyInteractionPostView {
	cover := ""
	if len(p.Attachments) > 0 && s.store != nil {
		cover = AttachmentURL(p.Attachments[0])
	}
	return MyInteractionPostView{
		ID:            p.ID,
		Title:         p.Title,
		Board:         string(p.Board),
		CoverURL:      cover,
		LikeCount:     p.LikeCount,
		FavoriteCount: p.FavoriteCount,
		ReplyCount:    p.ReplyCount,
		ClickCount:    p.ClickCount,
	}
}

// ListMyReactions 分页查询当前用户发起的帖子点赞/收藏（含匿名反应，排除软删帖）。
func (s *Service) ListMyReactions(ctx context.Context, userID int64, filterType string, after InteractionCursor, limit int) (*MyReactionsListView, error) {
	if userID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	kind, err := parseMyReactionFilter(filterType)
	if err != nil {
		return nil, err
	}
	limit = clampMyInteractionsLimit(limit)

	rows, err := s.repo.ListMyReactions(ctx, userID, kind, after, limit+1)
	if err != nil {
		return nil, err
	}
	var next string
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next = pagination.Encode(pagination.Cursor{Time: last.CreatedAt, ID: last.ID})
	}

	items := make([]MyReactionItemView, 0, len(rows))
	for _, r := range rows {
		items = append(items, MyReactionItemView{
			ID:        r.ID,
			Type:      string(r.Kind),
			CreatedAt: r.CreatedAt.UTC(),
			Post:      s.myPostView(r.Post),
		})
	}
	return &MyReactionsListView{Items: items, Next: next}, nil
}

// ListMyComments 分页查询当前用户发表且未软删的评论（排除软删帖）。
func (s *Service) ListMyComments(ctx context.Context, authorID int64, after InteractionCursor, limit int) (*MyCommentsListView, error) {
	if authorID <= 0 {
		return nil, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	limit = clampMyInteractionsLimit(limit)

	rows, err := s.repo.ListMyComments(ctx, authorID, after, limit+1)
	if err != nil {
		return nil, err
	}
	var next string
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next = pagination.Encode(pagination.Cursor{Time: last.PublishedAt, ID: last.ID})
	}

	items := make([]MyCommentItemView, 0, len(rows))
	for _, r := range rows {
		items = append(items, MyCommentItemView{
			ID:            r.ID,
			PostID:        r.PostID,
			ParentReplyID: r.ParentReplyID,
			Body:          r.Body,
			PublishedAt:   r.PublishedAt.UTC(),
			LikeCount:     r.LikeCount,
			LikedByMe:     r.LikedByMe,
			IsMine:        true,
			Post:          s.myPostView(r.Post),
		})
	}
	return &MyCommentsListView{Items: items, Next: next}, nil
}

// ---------- HTTP handlers ----------

// decodeInteractionCursor 解码 (时间, ID) 二元组游标；非法游标映射 CodeInvalidCursor。
func decodeInteractionCursor(raw string) (InteractionCursor, error) {
	if raw == "" {
		return InteractionCursor{}, nil
	}
	cur, ok := pagination.Decode(raw)
	if !ok {
		return InteractionCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	return InteractionCursor{CreatedAt: cur.Time, ID: cur.ID}, nil
}

func myReactionsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			after, err := decodeInteractionCursor(c.Query("cursor"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			limit, err := parseLimit(c.Query("limit"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			res, err := svc.ListMyReactions(c.Request.Context(), uid, c.Query("type"), after, limit)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusOK, res)
		})
	}
}

func myCommentsHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			after, err := decodeInteractionCursor(c.Query("cursor"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			limit, err := parseLimit(c.Query("limit"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			res, err := svc.ListMyComments(c.Request.Context(), uid, after, limit)
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusOK, res)
		})
	}
}
