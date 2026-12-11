package feed

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// 单页条数上限。客户端传更大值时按上限处理而不是报错——
// 分页大小是表现层偏好，不值得因此让整个请求失败。
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// Service 是内容流的业务门面。
type Service struct {
	repo Repo
	now  func() time.Time

	// 画像能力（装配层注入，可为 nil —— 未装配时推荐相关方法返回错误）。
	affinity AffinityRepo
	profiles ProfileProvider
	keywords KeywordProvider

	// tickets 是回灌票据验证器（装配层注入）。
	//
	// nil 表示未装配 —— 此时回灌端点一律拒绝（fail-closed）。
	// 宁可让回灌功能不可用，也不能在无票据校验的情况下
	// 放开「任意登录用户可灌任意内容」。
	tickets IngestTicketVerifier

	// reviewRepo 是管理端核对所需的存储（装配层注入）。
	// nil 表示未启用 —— 核对端点返回 503，不影响内容流本身。
	reviewRepo ReviewRepo

	// 回灌刷新能力（装配层注入）。
	//
	// nil 表示未启用 —— /feed 不下发配方，回灌时间也不更新。
	// 这是安全默认：刷新是增强功能，缺能力时退化为纯读接口。
	ingestState IngestStateRepo
	recipes     RecipeProvider

	// logger 用于记录旁路失败（刷新判定、进流等）。可为 nil。
	logger *slog.Logger

	// clickDedup 是点击防刷限流器（可为 nil；nil 时不防刷直接累加）。
	clickDedup ClickDedup

	// postClickHook 是帖子点击旁路回调（可为 nil；用于同步增加 posts.click_count）。
	postClickHook func(ctx context.Context, postID, userID int64)
}

// ClickDedup 是点击防刷的窄接口（装配层可由 Redis/内存限流器实现）。
type ClickDedup interface {
	AllowClick(ctx context.Context, key string, ttl time.Duration) bool
}

// WithClickDedup 注入点击防刷器。
func (s *Service) WithClickDedup(d ClickDedup) *Service {
	s.clickDedup = d
	return s
}

// WithPostClickHook 注入帖子点击旁路回调（当点击条目为 SourcePost 时调用）。
func (s *Service) WithPostClickHook(h func(ctx context.Context, postID, userID int64)) *Service {
	s.postClickHook = h
	return s
}

// Logger 返回注入的日志器（可为 nil）。供 handler 记录旁路失败。
func (s *Service) Logger() *slog.Logger { return s.logger }

// WithLogger 注入日志器。
func (s *Service) WithLogger(l *slog.Logger) *Service {
	s.logger = l
	return s
}

// New 构造 Service。
func New(repo Repo) *Service {
	if repo == nil {
		panic("feed: New 需要非 nil 的 Repo")
	}
	return &Service{repo: repo, now: time.Now}
}

// WithReview 注入管理端核对存储。
func (s *Service) WithReview(r ReviewRepo) *Service {
	s.reviewRepo = r
	return s
}

// WithIngestTickets 注入回灌票据验证器。
//
// 不注入时回灌端点返回 503：功能未就绪比功能不安全好。
func (s *Service) WithIngestTickets(v IngestTicketVerifier) *Service {
	s.tickets = v
	return s
}

// WithClock 注入时钟（测试用）。
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// Page 是一页流内容。
type Page struct {
	Items   []*Item
	Next    Cursor
	HasMore bool
	// Total 不做：content 流的 COUNT(*) 在几十万行时很慢，
	// 而「无限滚动」本来就不需要总数。客户端只看 hasMore。
}

// List 取一页内容流。
//
// 参数校验口径：
//   - limit 超上限按上限**截断**（不报错）；
//   - source 未知值**报错**（不能静默退化成不过滤，否则用户以为筛了）；
//   - cursor 非法**报错**（静默当第一页会让用户翻页时突然回到顶部）。
func (s *Service) List(ctx context.Context, q Query, cursorRaw string, limit int) (Page, error) {
	var page Page

	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	// 来源白名单校验
	if rawSource := strings.TrimSpace(string(q.Source)); rawSource != "" {
		st, ok := ParseSource(rawSource)
		if !ok {
			return page, fmt.Errorf("%w：%q", ErrInvalidSource, rawSource)
		}
		q.Source = st
	}

	// 游标解析
	after := Cursor{}
	if raw := strings.TrimSpace(cursorRaw); raw != "" {
		c, ok := DecodeCursor(raw)
		if !ok {
			return page, ErrInvalidCursor
		}
		after = c
	}

	items, hasMore, err := s.repo.List(ctx, q, after, limit)
	if err != nil {
		return page, err
	}
	page.Items = items
	page.HasMore = hasMore

	// 下一页游标取本页最后一条。
	//
	// Layer 必须用**同一时刻**重算：repo 返回的 items 没带 layer 字段，
	// 而游标需要它来保证跨层翻页的确定性。
	now := s.now()
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		page.Next = Cursor{
			Layer:  int(LayerOf(last, now)),
			Pinned: last.Pinned,
			FeedAt: last.FeedAt,
			ID:     last.ID,
		}
	}
	return page, nil
}

// ErrInvalidCursor 表示游标无法解析。
var ErrInvalidCursor = errors.New("feed: 游标非法")

// Upsert 写入/更新一条流内容（供各源 adapter 调用）。
func (s *Service) Upsert(ctx context.Context, it *Item) error {
	return s.repo.Upsert(ctx, it)
}

// Get 取单条详情（**读者侧**：已软删的一律不可见）。
//
// 过滤放在 Service 层而不是 repo：repo.FindByID 的契约是「含已软删」，
// 因为 affinity 的采集路径也要按 id 取条目（那些条目可能已被软删但
// 仍要参与历史统计）。读者侧的可见性判断属于业务规则，不该下沉到仓储。
//
// 曾经这条路直接透传 repo：删除的公告/活动在 /feed 列表里消失了，
// 但 GET /feed/{id} 仍返回 200 和完整正文——撤回有 404 保护，
// 删除反而没有，两条语义相近的入口行为不一致。
func (s *Service) Get(ctx context.Context, id int64) (*Item, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	it, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, ErrNotFound
	}
	if !it.DeletedAt.IsZero() {
		// 与列表同口径：删了就是不存在，不泄露「这条曾经存在」。
		return nil, ErrNotFound
	}
	return it, nil
}

// EncodeCursor 把游标编成不透明串（供 handler 输出）。
//
// 为什么不复用 pagination.Encode：它只有 (Time, ID, Flag bool) 三个维度，
// 装不下 Layer(0~3)。而改共享包会影响公告/帖子/消息三个域——不值得为了
// 一个域的额外维度去动公共契约。
//
// 编码格式：base64url("<unixNano>|<id>|<layer>|<pinned 0|1>")
//
// **必须用 UnixNano**：PG timestamptz 是微秒精度，毫秒编码会让同一毫秒内的
// 多行在翻页时被整批跳过——这是本项目在公告域踩过的真实 bug
// （见 internal/pagination 的包注释）。
func EncodeCursor(c Cursor) string {
	pin := "0"
	if c.Pinned {
		pin = "1"
	}
	raw := strconv.FormatInt(c.FeedAt.UnixNano(), 10) + "|" +
		strconv.FormatInt(c.ID, 10) + "|" +
		strconv.Itoa(c.Layer) + "|" + pin
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeCursor 解析游标。空串返回零值（第一页）。
//
// 任何格式问题都返回 ok=false，由调用方映射成 invalid_cursor。
// 兼容性：3 段（旧格式，无 layer）按 layer=0 处理，
// 避免客户端在灰度期间持有旧游标时分页突然报错。
func DecodeCursor(raw string) (Cursor, bool) {
	if strings.TrimSpace(raw) == "" {
		return Cursor{}, true
	}
	dec, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return Cursor{}, false
	}
	parts := strings.Split(string(dec), "|")
	if len(parts) != 3 && len(parts) != 4 {
		return Cursor{}, false
	}
	ns, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return Cursor{}, false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return Cursor{}, false
	}

	// 3 段旧格式：(ns, id, pinned)
	if len(parts) == 3 {
		pinned := parts[2] == "1"
		return Cursor{FeedAt: time.Unix(0, ns).UTC(), ID: id, Layer: 0, Pinned: pinned}, true
	}

	// 4 段新格式：(ns, id, layer, pinned)
	layer, err := strconv.Atoi(parts[2])
	if err != nil || layer < 0 || int(Layer(layer)) > int(LayerCold) {
		return Cursor{}, false
	}
	pinned := parts[3] == "1"
	return Cursor{FeedAt: time.Unix(0, ns).UTC(), ID: id, Layer: layer, Pinned: pinned}, true
}
