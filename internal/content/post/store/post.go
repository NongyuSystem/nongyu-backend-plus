package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/content/post"
)

// PostMemoryRepo 是 post.Repo 的内存实现。
//
// 放 platform 子包而非业务域内（README 架构约束第 4 条），与
// AnnouncementMemoryRepo / MessageMemoryRepo 同构。
//
// 反应表的唯一性（同一用户 + 同一靶子 + 同一种反应只算一次）在这里用
// map 键 + 互斥锁实现——对应 PG 的复合唯一索引，是「取消即删行、
// 重复点赞不叠加」这条语义的物理承载。
type PostMemoryRepo struct {
	mu          sync.Mutex
	posts       map[int64]*post.Post
	replies     map[int64]*post.Reply
	reaction    map[string]*post.Reaction
	reports     map[string]*post.Report
	seqPost     int64
	seqReply    int64
	seqReaction int64
	seqReport   int64
	nowFn       func() time.Time
}

// NewPostMemoryRepo 构造内存仓储。nowFn 可为 nil。
func NewPostMemoryRepo(nowFn func() time.Time) *PostMemoryRepo {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PostMemoryRepo{
		posts:    map[int64]*post.Post{},
		replies:  map[int64]*post.Reply{},
		reaction: map[string]*post.Reaction{},
		reports:  map[string]*post.Report{},
		nowFn:    nowFn,
	}
}

// reportKey 是举报唯一键：同一举报人 + 同一靶子类型 + 同一靶子 id 只允许一条。
// 与 PG 的 uq_post_reports_target_reporter 唯一约束一一对应。
func reportKey(tt post.TargetType, targetID, reporterID int64) string {
	return string(tt) + "\x00" + itoa64(targetID) + "\x00" + itoa64(reporterID)
}

// reactionKey 是反应唯一键：同一用户 + 同一靶子 + 同一种反应。
//
// 用 \x00 分隔而不是 ':'：靶子 id 是数字不会含分隔符，但类型/种类是外部
// 传入的字符串，用可见字符拼接会给「看起来不同实则应合并」的组合留缝隙。
func reactionKey(rt post.ReactionKind, tt post.TargetType, targetID, userID int64) string {
	return string(rt) + "\x00" + string(tt) + "\x00" +
		itoa64(targetID) + "\x00" + itoa64(userID)
}

// Create 实现 post.Repo。
func (r *PostMemoryRepo) Create(_ context.Context, p *post.Post) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seqPost++
	p.ID = r.seqPost
	now := r.nowFn()
	if p.PublishedAt.IsZero() {
		p.PublishedAt = now
	}
	if p.HotScore == 0 {
		recomputeHotScore(p, now)
	}
	p.CreatedAt, p.UpdatedAt = now, now
	r.posts[p.ID] = clonePost(p)
	return nil
}

// Update 实现 post.Repo。
func (r *PostMemoryRepo) Update(_ context.Context, p *post.Post) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, ok := r.posts[p.ID]
	if !ok || old.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	cp := clonePost(p)
	cp.CreatedAt = old.CreatedAt
	cp.UpdatedAt = r.nowFn()
	// 互动计数与热度分由互动/定时重算路径维护，Update 不覆盖。
	cp.ClickCount = old.ClickCount
	cp.LikeCount = old.LikeCount
	cp.FavoriteCount = old.FavoriteCount
	cp.ReplyCount = old.ReplyCount
	cp.HotScore = old.HotScore
	r.posts[p.ID] = cp
	// **回写到入参**：调用方（服务层）随后会把 p 直接当响应返回，
	// 只更新副本会让客户端拿到旧 updatedAt，看起来像「保存没生效」。
	p.CreatedAt, p.UpdatedAt = cp.CreatedAt, cp.UpdatedAt
	p.ClickCount, p.LikeCount = cp.ClickCount, cp.LikeCount
	p.FavoriteCount, p.ReplyCount, p.HotScore = cp.FavoriteCount, cp.ReplyCount, cp.HotScore
	return nil
}

// FindByID 实现 post.Repo（含已软删行）。
func (r *PostMemoryRepo) FindByID(_ context.Context, id int64) (*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.posts[id]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	return clonePost(p), nil
}

// FindByAttachmentKey 实现 post.Repo：attachments 里含该 key 的未软删帖子。
func (r *PostMemoryRepo) FindByAttachmentKey(_ context.Context, key string) ([]*post.Post, error) {
	if key == "" {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*post.Post
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		for _, k := range p.Attachments {
			if k == key {
				out = append(out, clonePost(p))
				break
			}
		}
	}
	return out, nil
}

// List 实现 post.Repo。
func (r *PostMemoryRepo) List(_ context.Context, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		// 读者侧只看已发布：待审帖不该出现在公开列表。
		// 与 PG 实现的 `status = 'published'` 同一口径。
		if p.Status != "" && p.Status != post.StatusPublished {
			continue
		}
		if board != "" && p.Board != board {
			continue
		}
		if !post.AfterCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListByAuthor 实现 post.Repo（「我的帖子」：按作者过滤，board 为空表示跨板块）。
//
// 与 List 的差别只有 authorID 一个条件，但单列方法而不是加可选参数：
// 见 repo 接口处的说明——参数化会让「漏传 0 = 看到全站」成为静默越权。
func (r *PostMemoryRepo) ListByAuthor(_ context.Context, authorID int64, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		if p.AuthorID != authorID {
			continue
		}
		if board != "" && p.Board != board {
			continue
		}
		if !post.AfterCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListPublicByAuthor 实现 post.Repo（别人的主页看他的公开帖）。
//
// 与 ListByAuthor 的差别：只取 published 且**非匿名**的。
// 匿名帖对外不展示作者，所以不能出现在「某人的帖子」里。
func (r *PostMemoryRepo) ListPublicByAuthor(_ context.Context, authorID int64, board post.Board, after post.PageCursor, limit int) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		if p.AuthorID != authorID {
			continue
		}
		if p.Status != post.StatusPublished {
			continue
		}
		if p.Anonymous {
			continue
		}
		if board != "" && p.Board != board {
			continue
		}
		if !post.AfterCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// AuthorPublicStats 实现 post.Repo（该作者公开帖的互动总量）。
//
// 与 PG 同口径：published 且非匿名；匿名帖若计入会反推匿名存在。
func (r *PostMemoryRepo) AuthorPublicStats(_ context.Context, authorID int64) (post.AuthorStats, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var s post.AuthorStats
	if authorID <= 0 {
		return s, nil
	}
	for _, p := range r.posts {
		if p.AuthorID != authorID || p.DeletedAt != nil {
			continue
		}
		if p.Status != post.StatusPublished || p.Anonymous {
			continue
		}
		s.PostCount++
		s.ClickCount += p.ClickCount
		s.LikeCount += p.LikeCount
		s.FavoriteCount += p.FavoriteCount
	}
	return s, nil
}

// ListByDetail 实现 post.Repo（按 detail 字段精确匹配）。
//
// 匹配规则与 PG 版保持一致：**大小写不敏感**的字符串相等。
// 用 strings.EqualFold 而不是 ==：教师名/课程名是人工录入的自然语言，
// 「王老师」与「王老师」不该因为大小写或全角差异而查不到（虽然中文
// 无大小写，但课程名常含英文，如「C语言」与「c语言」）。
func (r *PostMemoryRepo) ListByDetail(_ context.Context, board post.Board, match map[string]string, after post.PageCursor, limit int) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		if board != "" && p.Board != board {
			continue
		}
		if !detailMatches(p.Detail, match) {
			continue
		}
		if !post.AfterCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// detailMatches 判断 detail 是否满足全部条件（AND）。
func detailMatches(detail map[string]any, match map[string]string) bool {
	for k, want := range match {
		raw, ok := detail[k]
		if !ok {
			return false
		}
		s, ok := raw.(string)
		if !ok {
			return false // 只支持字符串字段的匹配
		}
		if !strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(want)) {
			return false
		}
	}
	return true
}

// ListAll 实现 post.Repo（管理端：跨板块）。
//
// status 为空表示不过滤；非空时只看该状态（找待审帖用）。
func (r *PostMemoryRepo) ListAll(_ context.Context, after post.PageCursor, limit int, status string) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		// 空串不过滤；非空时精确匹配。
		// 空状态的帖子按 published 处理（与 PG 的 statusOrDefault 一致）。
		if status != "" && statusOrPublishedMem(p.Status) != status {
			continue
		}
		if !post.AfterCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListHot 实现 post.Repo（按 hotScore DESC, publishedAt DESC, id DESC）。
func (r *PostMemoryRepo) ListHot(_ context.Context, board post.Board, after post.HotCursor, limit int) ([]*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Post, 0, len(r.posts))
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		// 热门榜也是读者侧：待审帖不该上榜。
		if p.Status != "" && p.Status != post.StatusPublished {
			continue
		}
		if board != "" && p.Board != board {
			continue
		}
		if !post.AfterHotCursor(p, after) {
			continue
		}
		out = append(out, clonePost(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return post.LessForHotOrder(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// IncrementClick 实现 post.Repo：未软删行 click_count+1 并刷新 hot_score。
func (r *PostMemoryRepo) IncrementClick(_ context.Context, id int64, now time.Time) (*post.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.posts[id]
	if !ok || p.DeletedAt != nil {
		return nil, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if now.IsZero() {
		now = r.nowFn()
	}
	p.ClickCount++
	recomputeHotScore(p, now)
	return clonePost(p), nil
}

// RecomputeHotScores 实现 post.Repo：重算窗口内未删帖的 hot_score。
func (r *PostMemoryRepo) RecomputeHotScores(_ context.Context, now time.Time, window time.Duration) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.IsZero() {
		now = r.nowFn()
	}
	var cutoff time.Time
	if window > 0 {
		cutoff = now.Add(-window)
	}
	var updated int64
	for _, p := range r.posts {
		if p.DeletedAt != nil {
			continue
		}
		if window > 0 && p.PublishedAt.Before(cutoff) {
			continue
		}
		recomputeHotScore(p, now)
		updated++
	}
	return updated, nil
}

func recomputeHotScore(p *post.Post, now time.Time) {
	p.HotScore = content.HotScore(p.Metrics(), now.Sub(p.PublishedAt), content.DefaultPostPrior)
}

// MarkDeleted 实现 post.Repo。
func (r *PostMemoryRepo) MarkDeleted(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.posts[id]
	if !ok {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if p.DeletedAt != nil {
		return nil // 幂等
	}
	t := at
	p.DeletedAt = &t
	p.UpdatedAt = at
	return nil
}

// SetStatus 实现 post.Repo：修改审核状态。
func (r *PostMemoryRepo) SetStatus(_ context.Context, id int64, status, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.posts[id]
	if !ok || p.DeletedAt != nil {
		return apperr.Errorf(apperr.CodeNotFound, "帖子不存在或已删除")
	}
	p.Status = status
	// 空串表示不改原因（与 PG 的 COALESCE(NULLIF(...)) 同语义）。
	if reason != "" {
		p.ModerationReason = reason
	}
	return nil
}

// CreateReply 实现 post.Repo。
func (r *PostMemoryRepo) CreateReply(_ context.Context, rp *post.Reply) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seqReply++
	rp.ID = r.seqReply
	now := r.nowFn()
	if rp.PublishedAt.IsZero() {
		rp.PublishedAt = now
	}
	r.replies[rp.ID] = cloneReply(rp)
	if p, ok := r.posts[rp.PostID]; ok && p.DeletedAt == nil {
		p.ReplyCount++
		recomputeHotScore(p, now)
	}
	return nil
}

// ListReplies 实现 post.Repo（publishedAt 升序）。
func (r *PostMemoryRepo) ListReplies(_ context.Context, postID int64, limit int) ([]*post.Reply, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*post.Reply, 0, 8)
	for _, rp := range r.replies {
		if rp.PostID != postID || rp.DeletedAt != nil {
			continue
		}
		out = append(out, cloneReply(rp))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].PublishedAt.Equal(out[j].PublishedAt) {
			return out[i].PublishedAt.Before(out[j].PublishedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// FindReplyByID 实现 post.Repo。
func (r *PostMemoryRepo) FindReplyByID(_ context.Context, id int64) (*post.Reply, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rp, ok := r.replies[id]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "留言不存在")
	}
	return cloneReply(rp), nil
}

// MarkReplyDeleted 实现 post.Repo（幂等软删）。
func (r *PostMemoryRepo) MarkReplyDeleted(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rp, ok := r.replies[id]
	if !ok {
		return apperr.Errorf(apperr.CodeNotFound, "留言不存在")
	}
	if rp.DeletedAt == nil {
		t := at
		rp.DeletedAt = &t
		if p, ok := r.posts[rp.PostID]; ok && p.DeletedAt == nil {
			if p.ReplyCount > 0 {
				p.ReplyCount--
			}
			now := at
			if now.IsZero() {
				now = r.nowFn()
			}
			recomputeHotScore(p, now)
		}
	}
	return nil
}

// MarkRepliesDeletedByPost 实现 post.Repo（级联软删某帖下全部未删留言）。
func (r *PostMemoryRepo) MarkRepliesDeletedByPost(_ context.Context, postID int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rp := range r.replies {
		if rp.PostID == postID && rp.DeletedAt == nil {
			t := at
			rp.DeletedAt = &t
		}
	}
	return nil
}

// AddReaction 实现 post.Repo（同键幂等）。
func (r *PostMemoryRepo) AddReaction(_ context.Context, rn *post.Reaction) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := reactionKey(rn.Kind, rn.TargetType, rn.TargetID, rn.UserID)
	if _, exists := r.reaction[key]; exists {
		return false, nil // 已赞过：幂等 no-op
	}
	r.seqReaction++
	cp := *rn
	cp.ID = r.seqReaction
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = r.nowFn()
	}
	rn.ID = cp.ID
	rn.CreatedAt = cp.CreatedAt
	r.reaction[key] = &cp
	if rn.TargetType == post.TargetPost {
		if p, ok := r.posts[rn.TargetID]; ok && p.DeletedAt == nil {
			switch rn.Kind {
			case post.ReactionLike:
				p.LikeCount++
			case post.ReactionFavorite:
				p.FavoriteCount++
			}
			recomputeHotScore(p, r.nowFn())
		}
	}
	return true, nil
}

// RemoveReaction 实现 post.Repo。
func (r *PostMemoryRepo) RemoveReaction(_ context.Context, tt post.TargetType, targetID int64, rt post.ReactionKind, userID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := reactionKey(rt, tt, targetID, userID)
	if _, exists := r.reaction[key]; !exists {
		return false, nil
	}
	delete(r.reaction, key)
	if tt == post.TargetPost {
		if p, ok := r.posts[targetID]; ok && p.DeletedAt == nil {
			switch rt {
			case post.ReactionLike:
				if p.LikeCount > 0 {
					p.LikeCount--
				}
			case post.ReactionFavorite:
				if p.FavoriteCount > 0 {
					p.FavoriteCount--
				}
			}
			recomputeHotScore(p, r.nowFn())
		}
	}
	return true, nil
}

// ReactionCounts 实现 post.Repo。
func (r *PostMemoryRepo) ReactionCounts(_ context.Context, tt post.TargetType, targetID int64) (int, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var likes, favs int
	for _, rn := range r.reaction {
		if rn.TargetType != tt || rn.TargetID != targetID {
			continue
		}
		switch rn.Kind {
		case post.ReactionLike:
			likes++
		case post.ReactionFavorite:
			favs++
		}
	}
	return likes, favs, nil
}

// HasReaction 实现 post.Repo。
func (r *PostMemoryRepo) HasReaction(_ context.Context, tt post.TargetType, targetID int64, rt post.ReactionKind, userID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.reaction[reactionKey(rt, tt, targetID, userID)]
	return ok, nil
}

// ReceivedSummary 实现 post.Repo。
func (r *PostMemoryRepo) ReceivedSummary(_ context.Context, authorID int64, todayStart time.Time, maxWatchers int) (post.ReceivedSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	type watcherKey struct {
		uid  int64
		anon bool
	}
	agg := make(map[watcherKey]*post.WatcherRow)
	var out post.ReceivedSummary

	for _, rn := range r.reaction {
		if rn.TargetType != post.TargetPost {
			continue
		}
		p, ok := r.posts[rn.TargetID]
		if !ok || p.DeletedAt != nil || p.AuthorID != authorID {
			continue
		}
		if rn.UserID == authorID {
			continue
		}
		switch rn.Kind {
		case post.ReactionLike:
			out.TotalLikes++
			if !rn.CreatedAt.Before(todayStart) {
				out.TodayLikes++
			}
		case post.ReactionFavorite:
			out.TotalFavorites++
			if !rn.CreatedAt.Before(todayStart) {
				out.TodayFavorites++
			}
		default:
			continue
		}
		wk := watcherKey{uid: rn.UserID, anon: rn.Anonymous}
		w, exists := agg[wk]
		if !exists {
			w = &post.WatcherRow{
				UserID:           rn.UserID,
				Anonymous:        rn.Anonymous,
				LastInteractedAt: rn.CreatedAt,
			}
			agg[wk] = w
		}
		w.InteractionCount++
		if rn.CreatedAt.After(w.LastInteractedAt) {
			w.LastInteractedAt = rn.CreatedAt
		}
	}

	watchers := make([]post.WatcherRow, 0, len(agg))
	for _, w := range agg {
		watchers = append(watchers, *w)
	}
	sort.Slice(watchers, func(i, j int) bool {
		if watchers[i].InteractionCount != watchers[j].InteractionCount {
			return watchers[i].InteractionCount > watchers[j].InteractionCount
		}
		if !watchers[i].LastInteractedAt.Equal(watchers[j].LastInteractedAt) {
			return watchers[i].LastInteractedAt.After(watchers[j].LastInteractedAt)
		}
		return watchers[i].UserID > watchers[j].UserID
	})
	if maxWatchers > 0 && len(watchers) > maxWatchers {
		watchers = watchers[:maxWatchers]
	}
	out.Watchers = watchers
	return out, nil
}

// ListReceivedInteractions 实现 post.Repo。
func (r *PostMemoryRepo) ListReceivedInteractions(_ context.Context, authorID int64, kind post.ReactionKind, after post.InteractionCursor, limit int) ([]post.ReceivedInteractionRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var rows []post.ReceivedInteractionRow
	for _, rn := range r.reaction {
		if rn.TargetType != post.TargetPost {
			continue
		}
		if kind != "" && rn.Kind != kind {
			continue
		}
		p, ok := r.posts[rn.TargetID]
		if !ok || p.DeletedAt != nil || p.AuthorID != authorID {
			continue
		}
		if rn.UserID == authorID {
			continue
		}
		if !after.Zero() {
			if rn.CreatedAt.After(after.CreatedAt) {
				continue
			}
			if rn.CreatedAt.Equal(after.CreatedAt) && rn.ID >= after.ID {
				continue
			}
		}
		atts := make([]string, len(p.Attachments))
		copy(atts, p.Attachments)
		rows = append(rows, post.ReceivedInteractionRow{
			ID:              rn.ID,
			Kind:            rn.Kind,
			CreatedAt:       rn.CreatedAt,
			Anonymous:       rn.Anonymous,
			ActorID:         rn.UserID,
			PostID:          p.ID,
			PostTitle:       p.Title,
			PostBoard:       p.Board,
			PostAttachments: atts,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// myPostSummary 抽取帖子摘要（含计数与附件 key 的副本）。
func myPostSummary(p *post.Post) post.MyPostSummaryRow {
	atts := make([]string, len(p.Attachments))
	copy(atts, p.Attachments)
	return post.MyPostSummaryRow{
		ID:            p.ID,
		Title:         p.Title,
		Board:         p.Board,
		Attachments:   atts,
		LikeCount:     p.LikeCount,
		FavoriteCount: p.FavoriteCount,
		ReplyCount:    p.ReplyCount,
		ClickCount:    p.ClickCount,
	}
}

// ListMyReactions 实现 post.Repo：按 (created_at DESC, id DESC) 列出我发起的帖子点赞/收藏。
// 自己的匿名反应对本人可见；关联帖子软删时排除。
func (r *PostMemoryRepo) ListMyReactions(_ context.Context, userID int64, kind post.ReactionKind, after post.InteractionCursor, limit int) ([]post.MyReactionRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var rows []post.MyReactionRow
	for _, rn := range r.reaction {
		if rn.TargetType != post.TargetPost || rn.UserID != userID {
			continue
		}
		if kind != "" && rn.Kind != kind {
			continue
		}
		p, ok := r.posts[rn.TargetID]
		if !ok || p.DeletedAt != nil {
			continue
		}
		if !after.Zero() {
			if rn.CreatedAt.After(after.CreatedAt) {
				continue
			}
			if rn.CreatedAt.Equal(after.CreatedAt) && rn.ID >= after.ID {
				continue
			}
		}
		rows = append(rows, post.MyReactionRow{
			ID:        rn.ID,
			Kind:      rn.Kind,
			CreatedAt: rn.CreatedAt,
			Post:      myPostSummary(p),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// ListMyComments 实现 post.Repo：按 (published_at DESC, id DESC) 列出我发表且未软删的评论。
// 关联帖子软删时排除；评论点赞数与 likedByMe 逐条现算（与详情口径一致）。
func (r *PostMemoryRepo) ListMyComments(_ context.Context, authorID int64, after post.InteractionCursor, limit int) ([]post.MyCommentRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var rows []post.MyCommentRow
	for _, rp := range r.replies {
		if rp.AuthorID != authorID || rp.DeletedAt != nil {
			continue
		}
		p, ok := r.posts[rp.PostID]
		if !ok || p.DeletedAt != nil {
			continue
		}
		if !after.Zero() {
			if rp.PublishedAt.After(after.CreatedAt) {
				continue
			}
			if rp.PublishedAt.Equal(after.CreatedAt) && rp.ID >= after.ID {
				continue
			}
		}
		var likeCount int
		var likedByMe bool
		for _, rn := range r.reaction {
			if rn.TargetType != post.TargetComment || rn.TargetID != rp.ID || rn.Kind != post.ReactionLike {
				continue
			}
			likeCount++
			if rn.UserID == authorID {
				likedByMe = true
			}
		}
		rows = append(rows, post.MyCommentRow{
			ID:            rp.ID,
			PostID:        rp.PostID,
			ParentReplyID: rp.ParentReplyID,
			Body:          rp.Body,
			PublishedAt:   rp.PublishedAt,
			LikeCount:     likeCount,
			LikedByMe:     likedByMe,
			Post:          myPostSummary(p),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].PublishedAt.Equal(rows[j].PublishedAt) {
			return rows[i].PublishedAt.After(rows[j].PublishedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// AddReport 实现 post.Repo：记录一条用户举报。
// 同一举报人对同一靶子重复举报时返回 created=false（幂等 no-op），
// 与 PG 的唯一约束 (target_type, target_id, reporter_id) 保持同一语义。
func (r *PostMemoryRepo) AddReport(_ context.Context, rep *post.Report) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := reportKey(rep.TargetType, rep.TargetID, rep.ReporterID)
	if _, ok := r.reports[key]; ok {
		return false, nil
	}
	r.seqReport++
	cp := *rep
	cp.ID = r.seqReport
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = r.nowFn()
	}
	r.reports[key] = &cp
	rep.ID = cp.ID
	rep.CreatedAt = cp.CreatedAt
	return true, nil
}

// ---------- 深拷贝 ----------

// statusOrPublishedMem 把空状态补成 published。
//
// 历史数据没写 status 时语义是「正常发布」，按 published 处理才能让
// 「按状态筛选」在内存实现里与 PG 实现（status 列有 DEFAULT 'published'）
// 表现一致——否则同一份数据在两种后端下筛出不同结果。
func statusOrPublishedMem(s string) string {
	if s == "" {
		return post.StatusPublished
	}
	return s
}

func clonePost(p *post.Post) *post.Post {
	cp := *p
	if p.EditedAt != nil {
		t := *p.EditedAt
		cp.EditedAt = &t
	}
	if p.DeletedAt != nil {
		t := *p.DeletedAt
		cp.DeletedAt = &t
	}
	if p.Attachments != nil {
		cp.Attachments = append([]string(nil), p.Attachments...)
	}
	// detail 必须深拷贝：它是 map，浅拷贝会让调用方改到仓储内部状态
	// （内存实现里这类 bug 极难发现——数据会「莫名其妙」被改掉）。
	if p.Detail != nil {
		cp.Detail = make(map[string]any, len(p.Detail))
		for k, v := range p.Detail {
			cp.Detail[k] = v
		}
	}
	return &cp
}

func cloneReply(rp *post.Reply) *post.Reply {
	cp := *rp
	if rp.DeletedAt != nil {
		t := *rp.DeletedAt
		cp.DeletedAt = &t
	}
	return &cp
}

// itoa64 是极简整数转字符串，避免为一个小转换引入 strconv 到本文件。
func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// 编译期确认。
var _ post.Repo = (*PostMemoryRepo)(nil)
