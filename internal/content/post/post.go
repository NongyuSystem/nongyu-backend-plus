// Package post 是帖子子域。
//
// 与 announcement 同属 content 父包下的兄弟子域，两者互不 import。
// 本包只依赖 platform（ObjectStore / Clock）、父包 content（Board 枚举）
// 与全仓共享的 apperr（错误码）；不 import server / app / identity / config，
// 也不 import 任何存储实现（实现放 <域>/store 子包（如 content/post/store））。
//
// 领域语义依据 docs/specs/spec-六类常见功能.md 的「帖子」节、「附件上传」节
// 与「错误码」「Testing Decisions」节。
package post

import (
	"encoding/base64"
	"math"
	"mime"
	"strconv"
	"strings"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content"
)

// Board 是帖子板块。继续复用父包枚举（type alias，不另立一套，
// 否则两个子域的板块判定会漂移）。
type Board = content.Board

const (
	BoardFeedback      = content.BoardFeedback
	BoardCourtyard     = content.BoardCourtyard
	BoardTeacherReview = content.BoardTeacherReview
	BoardCourseReview  = content.BoardCourseReview
)

// ParseBoard 解析板块取值。空串表示「未指定」，返回 false，由调用方决定语义
// （列表接口用零值 Board 表达「不过滤」）。
func ParseBoard(s string) (Board, bool) { return content.ParseBoard(s) }

// TargetType 是点赞/收藏的靶子类型。
type TargetType string

const (
	// TargetPost 靶子是一条帖子。
	TargetPost TargetType = "post"
	// TargetComment 靶子是一条留言。Spec 的「点赞/收藏」统一表里叫 comment，
	// 与回复端点路径里的 replies 不是同一个词，但指的是同一类靶子。
	TargetComment TargetType = "comment"
)

// ParseTargetType 解析靶子类型。
func ParseTargetType(s string) (TargetType, bool) {
	switch TargetType(s) {
	case TargetPost:
		return TargetPost, true
	case TargetComment:
		return TargetComment, true
	default:
		return "", false
	}
}

// ReactionKind 是一种反应。同一用户 + 同一靶子 + 同一种反应唯一（取消即删行）。
type ReactionKind string

const (
	ReactionLike     ReactionKind = "like"
	ReactionFavorite ReactionKind = "favorite"
)

// ParseReactionKind 解析反应类型。
func ParseReactionKind(s string) (ReactionKind, bool) {
	switch ReactionKind(s) {
	case ReactionLike:
		return ReactionLike, true
	case ReactionFavorite:
		return ReactionFavorite, true
	default:
		return "", false
	}
}

// 分页、字段与业务窗口上限。
const (
	DefaultPageSize = 20
	MaxPageSize     = 100

	MaxTitleLen     = 200
	MaxBodyLen      = 20000
	MaxReplyBodyLen = 5000

	// MaxAttachments 是单条帖子允许携带的附件对象 key 数量上限。
	MaxAttachments = 9
	// MaxAttachmentBytes 是单个附件 / 整个上传请求体的体积上限（5 MiB）。
	MaxAttachmentBytes int64 = 5 << 20

	// EditWindow 是发帖后可编辑的窗口。恰好 24h 时窗口已关闭（见 WithinEditWindow）。
	EditWindow = 24 * time.Hour

	// DefaultCacheTTL 是列表/详情缓存的短 TTL。
	DefaultCacheTTL = 30 * time.Second

	// cleanupTimeout 是异步附件清理的单次超时。
	//
	// 旁路任务必须自我约束：不设期限时，对象存储挂住会让 goroutine
	// 无限期阻塞，反复删帖就泄漏 goroutine。
	cleanupTimeout = 10 * time.Second

	// objectKeyPrefix 是帖子附件的对象 key 前缀。Spec 预留的
	// announcements/ 前缀本期不实现（ValidateAttachments 会拒掉）。
	objectKeyPrefix = "posts"
)

// Post 是一条帖子。
//
// AuthorID 只在服务端与 isMine 判定中使用：读者侧列表/详情**不下发**它，
// 作者本人靠响应里的 isMine 认出自己的帖子；只有 /admin/posts 才带真实作者。
type Post struct {
	ID          int64
	Board       Board
	Title       string
	Body        string
	Attachments []string // 只存对象 key，不存 URL

	// Detail 是该帖子类型专属的结构化字段（JSON 对象）。
	//
	// 为什么不给每个类型加固定列：类型会**由管理员持续新增**
	// （教师评价 → 课程评价 → 以后还有别的），每种都加列意味着
	// 每次都要改表结构 + 改 Go 结构体 + 改校验。用一个 JSONB 字段承载，
	// 新类型只往**规则表**里加一行，不动表结构也不动代码。
	//
	// 它的形状由 Board + 规则表（post_type_rule）共同约束：
	// 校验是**数据驱动**的，不是写死在代码里 —— 见 detail.go。
	Detail map[string]any

	PublishedAt time.Time
	EditedAt    *time.Time
	DeletedAt   *time.Time
	AuthorID    int64

	// Anonymous 表示匿名发布：对外不展示作者。
	//
	// 注意它**不抹掉 AuthorID**——匿名是「对外不展示」，不是「系统不知道」：
	//   - 管理端处理举报时要能查到真实作者（与身份证/手机号同一处理边界）；
	//   - 「我的帖子」要能列出自己发的匿名帖；
	//   - 本人编辑/删除仍要校验作者身份。
	//
	// 对外展示时用 DisplayAuthor() 判断，不要在 handler 里各自判 anonymous。
	Anonymous bool

	// Status 是帖子状态：published / pending / rejected。
	//
	// pending 是机器审核命中后的状态——作者可见、管理端可见，
	// 但公开列表与信息流都不返回。rejected 仅管理端可见。
	// 历史数据默认 published（见 migrations/0030 的说明：
	// 默认值若为 pending，一次迁移会把全站帖子变成不可见）。
	Status string

	// ModerationReason 是机器审核命中的原因说明（给作者与管理员看）。
	// 空串表示未命中或未审核。
	ModerationReason string

	ClickCount    int
	LikeCount     int
	FavoriteCount int
	ReplyCount    int
	HotScore      float64

	CreatedAt time.Time
	UpdatedAt time.Time
}

// AuthorStats 是某作者公开帖子的互动总量（2026-12-14）。
//
// 只统计 published 且非匿名帖：匿名帖若计入，别人看他的统计数字
// 就能反推出「他匿名发了东西」，等于把匿名揭开。
type AuthorStats struct {
	PostCount     int `json:"postCount"`
	ClickCount    int `json:"clickCount"`
	LikeCount     int `json:"likeCount"`
	FavoriteCount int `json:"favoriteCount"`
}

// Deleted 判断是否已软删。
func (p *Post) Deleted() bool { return p != nil && p.DeletedAt != nil }

// Metrics 返回帖子当前的四维互动计数（供热度计算与同步给信息流）。
func (p *Post) Metrics() content.Metrics {
	if p == nil {
		return content.Metrics{}
	}
	return content.Metrics{
		Clicks:    p.ClickCount,
		Likes:     p.LikeCount,
		Replies:   p.ReplyCount,
		Favorites: p.FavoriteCount,
	}
}

// SortOrder 是帖子列表的排序口径。
type SortOrder string

const (
	// SortHot 按热度分倒序（默认）。
	SortHot SortOrder = "hot"
	// SortLatest 按发布时间倒序。
	SortLatest SortOrder = "latest"
)

// ParseSortOrder 解析排序参数；空串默认返回 SortHot，未知取值返回 false。
func ParseSortOrder(s string) (SortOrder, bool) {
	switch SortOrder(s) {
	case "", SortHot:
		return SortHot, true
	case SortLatest:
		return SortLatest, true
	default:
		return "", false
	}
}

// HotCursor 是热度排序列表的游标。
//
// 排序键 (hotScore, publishedAt, id) 三元组：热度分倒序、发布时间倒序、同刻 ID 倒序。
type HotCursor struct {
	HotScore    float64
	PublishedAt time.Time
	ID          int64
}

// Zero 判断热度游标是否为零值（从最热开始）。
func (c HotCursor) Zero() bool { return c.ID == 0 && c.PublishedAt.IsZero() }

// LessForHotOrder 判断 a 是否排在 b 之前（HotScore 降序 → PublishedAt 降序 → ID 降序）。
func LessForHotOrder(a, b *Post) bool {
	if a.HotScore != b.HotScore {
		return a.HotScore > b.HotScore
	}
	if !a.PublishedAt.Equal(b.PublishedAt) {
		return a.PublishedAt.After(b.PublishedAt)
	}
	return a.ID > b.ID
}

// AfterHotCursor 判断 a 是否严格排在热度游标之后。
func AfterHotCursor(a *Post, c HotCursor) bool {
	if c.Zero() {
		return true
	}
	if a.HotScore != c.HotScore {
		return a.HotScore < c.HotScore
	}
	if !a.PublishedAt.Equal(c.PublishedAt) {
		return a.PublishedAt.Before(c.PublishedAt)
	}
	return a.ID < c.ID
}

// EncodeHotCursor 把热度游标编成不透明串。
//
// 格式：base64url("<math.Float64bits(HotScore)>|<PublishedAt.UnixNano()>|<ID>")。
// 用 Float64bits 无损编码 IEEE-754 位模式，避免十进制格式化精度损失导致翻页重复/漏条。
func EncodeHotCursor(c HotCursor) string {
	raw := strconv.FormatUint(math.Float64bits(c.HotScore), 10) + "|" +
		strconv.FormatInt(c.PublishedAt.UnixNano(), 10) + "|" +
		strconv.FormatInt(c.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeHotCursor 解析热度游标；空串返回零值（第一页），非法返回 CodeInvalidCursor。
func DecodeHotCursor(raw string) (HotCursor, error) {
	if raw == "" {
		return HotCursor{}, nil
	}
	dec, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	parts := strings.Split(string(dec), "|")
	if len(parts) != 3 {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	bits, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	score := math.Float64frombits(bits)
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	ns, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return HotCursor{}, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	return HotCursor{
		HotScore:    score,
		PublishedAt: time.Unix(0, ns).UTC(),
		ID:          id,
	}, nil
}

// Reply 是一条留言。
//
// 支持多级：ParentReplyID 为 0 表示直接评论帖子（一级评论），
// 非 0 指向同帖的另一条留言（父评论）。层级不设上限——数据层只存父指针，
// 「缩进封顶后压平」是客户端的展示决策，不进领域模型。
//
// 作者标识**存在但不下发**：对读者匿名（Q2/Q12），服务端仍必须知道是谁，否则
//   - 「评论被点赞 / 评论被回复」两个通知触发点算不出收件人；
//   - 将来的「我的留言」也无法实现。
//
// 区分「存不存」与「发不发」是这层的核心：AuthorID 在 handler 里
// 一律不进响应体，只在服务端与 isMine 判定中使用。
type Reply struct {
	ID     int64
	PostID int64
	Body   string
	// ParentReplyID 是父评论 id；0 表示一级评论（直接评论帖子）。
	// 非 0 时由 Service.AddReply 校验父评论存在、未软删且属于同一帖子。
	ParentReplyID int64
	// AuthorID 仅服务端使用，绝不下发给其它调用方。
	AuthorID int64
	// TargetUserID 是被回复的父评论作者（parentReplyID > 0 时）；0 表示一级评论。
	// 只记直接父评论作者，供「谁回复了我」与后续「我的互动」查询使用。
	TargetUserID int64
	PublishedAt  time.Time
	DeletedAt    *time.Time
}

// Deleted 判断是否已软删。
func (r *Reply) Deleted() bool { return r != nil && r.DeletedAt != nil }

// Reaction 是一次点赞/收藏。
//
// 唯一键是 (TargetType, TargetID, Kind, UserID)：同一用户对同一靶子的
// 同一种反应只算一次，取消即删除该行。
type Reaction struct {
	ID         int64
	TargetType TargetType
	TargetID   int64
	Kind       ReactionKind
	UserID     int64
	Anonymous  bool
	CreatedAt  time.Time
}

// ---------- 纯函数校验（Testing Decisions ①：无 IO，可单测） ----------

// ValidateBoard 校验并解析板块。空串非法（列表接口的「不过滤」另用零值
// Board 表达，不经过这里）。
func ValidateBoard(s string) (Board, error) {
	b, ok := ParseBoard(s)
	if !ok {
		return "", apperr.Errorf(apperr.CodeValidationFailed, "板块取值非法")
	}
	return b, nil
}

// ValidateAttachmentCount 校验附件数量上限。
func ValidateAttachmentCount(n int) error {
	if n > MaxAttachments {
		return apperr.Errorf(apperr.CodeTooManyAttachments, "附件最多 %d 张，得到 %d 张", MaxAttachments, n)
	}
	return nil
}

// ValidateAttachmentSize 校验单个体积上限。
func ValidateAttachmentSize(n int64) error {
	if n > MaxAttachmentBytes {
		return apperr.Errorf(apperr.CodeAttachmentTooLarge, "附件超过 %d 字节", MaxAttachmentBytes)
	}
	return nil
}

// ValidateText 校验标题/正文/留言的长度与空值。
func ValidateText(label, s string, max int) error {
	if s == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "%s不能为空", label)
	}
	if len(s) > max {
		return apperr.Errorf(apperr.CodeValidationFailed, "%s超长（上限 %d）", label, max)
	}
	return nil
}

// allowedMedia 是「嗅探出的 MIME → 规范扩展名」白名单。
//
// jpg 与 jpeg 是同一种编码，统一落 jpg；白名单按内容嗅探判定，
// 扩展名只是 key 的后缀，不作为准入依据。
//
// text/plain 对应 .txt：纯文本（笔记/说明类附件，客户端按 key 读取）。
// 注意 http.DetectContentType 对文本返回的是 "text/plain; charset=utf-8"，
// 带了我们不关心的参数——查询前必须先经 mime.ParseMediaType 归一化（见下）。
var allowedMedia = map[string]string{
	"image/jpeg": "jpg",
	"image/png":  "png",
	"image/webp": "webp",
	"image/gif":  "gif",
	"text/plain": "txt",
}

// ValidateMediaType 把嗅探出的 MIME 映射为白名单扩展名；不在白名单返回
// unsupported_media_type。
//
// http.DetectContentType 对文本返回 "text/plain; charset=utf-8"（带参数），
// 与 map 里的 "text/plain" 精确串不等；所以先 mime.ParseMediaType 剥掉参数、
// 统一小写，再查表。解析失败（异常形态）时按原始串（小写）兜底查询。
func ValidateMediaType(contentType string) (string, error) {
	mediaType := strings.ToLower(strings.TrimSpace(contentType))
	if parsed, _, err := mime.ParseMediaType(mediaType); err == nil && parsed != "" {
		mediaType = parsed
	}
	ext, ok := allowedMedia[mediaType]
	if !ok {
		return "", apperr.Errorf(apperr.CodeUnsupportedMedia, "不支持的附件格式：%s", contentType)
	}
	return ext, nil
}

// ValidateAttachments 校验 POST/PATCH 传入的附件 key 数组：
// 数量上限、非空、以及只允许本期实现的 posts/ 前缀。
//
// 前缀校验是刻意的：上传端点只签发 posts/ 前缀的 key，announcements/
// 前缀本期不实现；若允许任意 key，客户端就能把帖子挂到别人的对象上。
func ValidateAttachments(keys []string) error {
	if err := ValidateAttachmentCount(len(keys)); err != nil {
		return err
	}
	for _, k := range keys {
		if k == "" {
			return apperr.Errorf(apperr.CodeValidationFailed, "附件 key 不能为空")
		}
		if len(k) < len(objectKeyPrefix)+1 || k[:len(objectKeyPrefix)+1] != objectKeyPrefix+"/" {
			return apperr.Errorf(apperr.CodeValidationFailed, "附件 key 前缀非法")
		}
	}
	return nil
}

// WithinEditWindow 判断 publishedAt 发出的帖子在 now 是否仍可编辑。
//
// 边界按「24h 内」的严格口径：耗时 < 24h 可编辑，恰好 24h 或更久即锁定。
// 另外 fail-closed：若 now 早于 publishedAt（时钟回拨/数据异常）也不放行，
// 避免出现「未来时刻反而能编辑」的窗口。
func WithinEditWindow(publishedAt, now time.Time) bool {
	if now.Before(publishedAt) {
		return false
	}
	return now.Sub(publishedAt) < EditWindow
}
