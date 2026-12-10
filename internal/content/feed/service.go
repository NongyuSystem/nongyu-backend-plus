package feed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"nongyu-backend-plus/internal/pagination"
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
}

// New 构造 Service。
func New(repo Repo) *Service {
	if repo == nil {
		panic("feed: New 需要非 nil 的 Repo")
	}
	return &Service{repo: repo, now: time.Now}
}

// WithClock 注入时钟（测试用）。
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// Page 是一页流内容。
type Page struct {
	Items    []*Item
	Next     Cursor
	HasMore  bool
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
		c, ok := pagination.Decode(raw)
		if !ok {
			return page, ErrInvalidCursor
		}
		after = FromPagination(c.Time, c.ID, c.Flag)
	}

	items, hasMore, err := s.repo.List(ctx, q, after, limit)
	if err != nil {
		return page, err
	}
	page.Items = items
	page.HasMore = hasMore

	// 下一页游标取本页最后一条。
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		page.Next = Cursor{Pinned: last.Pinned, FeedAt: last.FeedAt, ID: last.ID}
	}
	return page, nil
}

// ErrInvalidCursor 表示游标无法解析。
var ErrInvalidCursor = errors.New("feed: 游标非法")

// Upsert 写入/更新一条流内容（供各源 adapter 调用）。
func (s *Service) Upsert(ctx context.Context, it *Item) error {
	return s.repo.Upsert(ctx, it)
}

// Get 取单条详情。
func (s *Service) Get(ctx context.Context, id int64) (*Item, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	return s.repo.FindByID(ctx, id)
}

// EncodeCursor 把游标编成不透明串（供 handler 输出）。
//
// 转调全仓共享实现：它已处理「UnixNano 精度」这个曾经踩过的坑
// （用毫秒会让同一毫秒内的多行在翻页时被整批跳过）。
func EncodeCursor(c Cursor) string {
	return pagination.Encode(pagination.Cursor{Time: c.FeedAt, ID: c.ID, Flag: c.Pinned})
}
