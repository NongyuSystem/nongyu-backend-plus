package post

import "time"

// 响应体（对外 JSON 形状）。
//
// 从 handler.go 拆出：这些 struct 是**协议契约**，不是 handler 逻辑。
// 与 handler 分开后，改响应形状不需要读 800 行的 handler 文件。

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

// reactionResultView 是帖子点赞/收藏写接口的响应：回传最新计数与自己的反应状态，
// 前端不再需要「乐观更新后拉一次详情」或自己维护计数。
// 计数取自 post_reactions 实时聚合（与详情同一口径），write 与 count 在同一次请求内完成。
type reactionResultView struct {
	Status        string `json:"status"`
	LikeCount     int    `json:"likeCount"`
	FavoriteCount int    `json:"favoriteCount"`
	LikedByMe     bool   `json:"likedByMe"`
	FavoritedByMe bool   `json:"favoritedByMe"`
}

// commentReactionResultView 是评论点赞写接口的响应。
// Spec 只给评论开放点赞（没有评论收藏），所以不带 favorite 字段。
type commentReactionResultView struct {
	Status    string `json:"status"`
	LikeCount int    `json:"likeCount"`
	LikedByMe bool   `json:"likedByMe"`
}

type replyView struct {
	ID          int64     `json:"id"`
	PostID      int64     `json:"postId"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"publishedAt"`
	// 父评论 id；0 表示一级评论（直接评论帖子）。非 0 指向同帖另一条评论。
	// 客户端据此画「回复 @N楼」标签（楼层由列表顺序现算，作者匿名不提供昵称）。
	ParentReplyID int64 `json:"parentReplyId"`
	// 该评论的点赞数（逐请求现算，不缓存；与帖子的 likeCount 同一口径）。
	LikeCount int `json:"likeCount"`
	// 留言作者**不下发**（匿名），但下面两个「我」相关字段要下发：
	// - likedByMe：前端把点赞按钮画成已选中态；
	// - isMine：作者本人据此显示「删除我的评论」入口（ anonymity 不破，
	//   只有登录用户能认出自己那条，其他人恒 false）。
	LikedByMe bool `json:"likedByMe"`
	IsMine    bool `json:"isMine"`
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
