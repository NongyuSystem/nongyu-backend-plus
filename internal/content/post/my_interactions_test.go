package post_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/content/post"
	poststore "nongyu-backend-plus/internal/content/post/store"
	"nongyu-backend-plus/internal/platform"
)

// myInteractionsFixture 构造发起侧「我的互动」HTTP 测试所需环境。
type myInteractionsFixture struct {
	t       *testing.T
	clk     *stepClock
	repo    *poststore.PostMemoryRepo
	svc     *post.Service
	router  *gin.Engine
	uid     int64
	base    time.Time
	p1, p2  *post.Post
	posts   []*post.Post
	likeIDs []int64 // 按 (createdAt DESC, id DESC) 排序的可见点赞 ID
	favIDs  []int64 // 按 (createdAt DESC, id DESC) 排序的可见收藏 ID
	allIDs  []int64 // 按 (createdAt DESC, id DESC) 排序的全部可见反应 ID
	c1, c2  *post.Reply
}

func newMyInteractionsFixture(t *testing.T) *myInteractionsFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := &stepClock{cur: base}
	obj := platform.NewMemoryObjectStore()
	if _, err := obj.Put(context.Background(), "posts/cover1.jpg", bytes.NewReader([]byte("img")), 3, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	repo := poststore.NewPostMemoryRepo(clk.Now)
	svc := post.New(post.Options{Repo: repo, Clock: clk, ObjectStore: obj})

	r := gin.New()
	f := &myInteractionsFixture{t: t, clk: clk, repo: repo, svc: svc, router: r, base: base}
	post.RegisterPublic(r, svc, f.userIDOf)
	post.RegisterSession(r, svc, f.userIDOf)

	ctx := context.Background()
	// 作者 100 发 5 篇帖，p1 带封面；p3 稍后软删。
	specs := []struct {
		title string
		board post.Board
		atts  []string
	}{
		{"帖子一", post.BoardCourtyard, []string{"posts/cover1.jpg"}},
		{"帖子二", post.BoardFeedback, nil},
		{"软删帖", post.BoardCourtyard, nil},
		{"帖子四", post.BoardCourtyard, nil},
		{"帖子五", post.BoardCourtyard, nil},
	}
	for _, sp := range specs {
		p := &post.Post{
			Board: sp.board, Title: sp.title, Body: "正文",
			Attachments: sp.atts, AuthorID: 100, PublishedAt: base,
		}
		if err := repo.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		f.posts = append(f.posts, p)
	}
	f.p1, f.p2 = f.posts[0], f.posts[1]
	p3, p4 := f.posts[2], f.posts[3]

	// 为帖子产生一些计数，验证 post 摘要里的四维计数来自 posts 行。
	if _, err := svc.RecordClick(ctx, f.p1.ID, 300); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 400, string(post.TargetPost), f.p1.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 400, string(post.TargetPost), f.p1.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatal(err)
	}

	// 用户 300 发起的反应（含匿名、含软删帖上的、同时间戳并列）：
	// +1m 匿名点赞 p1（本人可见，不做匿名遮蔽）
	clk.cur = base.Add(time.Minute)
	if err := svc.ReactWithOptions(ctx, 300, string(post.TargetPost), f.p1.ID, string(post.ReactionLike), true, true); err != nil {
		t.Fatal(err)
	}
	// +2m 收藏 p1
	clk.cur = base.Add(2 * time.Minute)
	if err := svc.React(ctx, 300, string(post.TargetPost), f.p1.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatal(err)
	}
	// +3m 点赞 p2
	clk.cur = base.Add(3 * time.Minute)
	if err := svc.React(ctx, 300, string(post.TargetPost), f.p2.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	// +4m / +5m 点赞、收藏 p3（p3 随后软删，应被排除）
	clk.cur = base.Add(4 * time.Minute)
	if err := svc.React(ctx, 300, string(post.TargetPost), p3.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	clk.cur = base.Add(5 * time.Minute)
	if err := svc.React(ctx, 300, string(post.TargetPost), p3.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatal(err)
	}
	// +6m 同一时刻：收藏 p2（先插入，ID 小）与点赞 p4（后插入，ID 大）→ 验证 ID 倒序兜底
	clk.cur = base.Add(6 * time.Minute)
	if err := svc.React(ctx, 300, string(post.TargetPost), f.p2.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 300, string(post.TargetPost), p4.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	// 其它用户 400 的点赞不能出现在 300 的列表里
	if err := svc.React(ctx, 400, string(post.TargetPost), p4.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}

	// 用户 300 发表 5 条评论（c1/c2 同刻并列；c4 在软删帖 p3 上；c5 显式软删）。
	clk.cur = base.Add(10 * time.Minute)
	c1, err := svc.AddReply(ctx, 300, f.p1.ID, 0, "评论一")
	if err != nil {
		t.Fatal(err)
	}
	f.c1 = c1
	c2, err := svc.AddReply(ctx, 300, f.p1.ID, c1.ID, "回复二")
	if err != nil {
		t.Fatal(err)
	}
	f.c2 = c2
	clk.cur = base.Add(11 * time.Minute)
	if _, err := svc.AddReply(ctx, 300, f.p2.ID, 0, "评论三"); err != nil {
		t.Fatal(err)
	}
	clk.cur = base.Add(12 * time.Minute)
	if _, err := svc.AddReply(ctx, 300, p3.ID, 0, "软删帖上的评论"); err != nil {
		t.Fatal(err)
	}
	clk.cur = base.Add(13 * time.Minute)
	c5, err := svc.AddReply(ctx, 300, f.p1.ID, 0, "待删的评论")
	if err != nil {
		t.Fatal(err)
	}
	// 其他用户的评论不能出现在 300 的列表里
	if _, err := svc.AddReply(ctx, 400, f.p1.ID, 0, "别人的评论"); err != nil {
		t.Fatal(err)
	}

	// 评论点赞：c1 被 300（本人）与 400 点赞 → 2 / likedByMe=true；
	// c2 仅被 400 点赞 + 400 收藏（评论收藏不计入） → 1 / likedByMe=false。
	if err := svc.React(ctx, 300, string(post.TargetComment), c1.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 400, string(post.TargetComment), c1.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 400, string(post.TargetComment), c2.ID, string(post.ReactionLike), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.React(ctx, 400, string(post.TargetComment), c2.ID, string(post.ReactionFavorite), true); err != nil {
		t.Fatal(err)
	}
	// 300 对帖子的点赞/收藏若误算进评论计数会污染结果，这里确认它们按 target_type 隔离。

	// 软删 p3（连同其评论级联软删）与 c5。
	if err := svc.Delete(ctx, 100, p3.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteReply(ctx, 300, f.p1.ID, c5.ID); err != nil {
		t.Fatal(err)
	}

	// 按时间倒序 + 同刻 ID 倒序推导期望的反应 ID 顺序（仅保留 p1/p2/p4/p5 上 300 的 5 条）。
	rows, err := repo.ListMyReactions(ctx, 300, "", post.InteractionCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		f.allIDs = append(f.allIDs, row.ID)
		if row.Kind == post.ReactionLike {
			f.likeIDs = append(f.likeIDs, row.ID)
		}
		if row.Kind == post.ReactionFavorite {
			f.favIDs = append(f.favIDs, row.ID)
		}
	}
	return f
}

func (f *myInteractionsFixture) userIDOf(*gin.Context) (int64, bool) {
	if f.uid <= 0 {
		return 0, false
	}
	return f.uid, true
}

func (f *myInteractionsFixture) get(path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, bytes.NewReader(nil))
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w
}

func (f *myInteractionsFixture) decodeError(w *httptest.ResponseRecorder) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		f.t.Fatalf("错误响应不是 JSON: %s: %v", w.Body.String(), err)
	}
	return m
}

func withCursor(path, cursor string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "cursor=" + cursor
}

// collectReactionPages 沿 next 游标翻完所有页，返回按页顺序拼接的条目。
func (f *myInteractionsFixture) collectReactionPages(path string) ([]post.MyReactionItemView, int) {
	f.t.Helper()
	var all []post.MyReactionItemView
	next := ""
	pages := 0
	for {
		url := path
		if next != "" {
			url = withCursor(url, next)
		}
		w := f.get(url)
		if w.Code != http.StatusOK {
			f.t.Fatalf("GET %s 期望 200，实际 %d: %s", url, w.Code, w.Body.String())
		}
		var res post.MyReactionsListView
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			f.t.Fatal(err)
		}
		all = append(all, res.Items...)
		pages++
		if res.Next == "" {
			return all, pages
		}
		next = res.Next
		if pages > 20 {
			f.t.Fatal("分页未收敛，疑似游标循环")
		}
	}
}

func (f *myInteractionsFixture) collectCommentPages(path string) ([]post.MyCommentItemView, int) {
	f.t.Helper()
	var all []post.MyCommentItemView
	next := ""
	pages := 0
	for {
		url := path
		if next != "" {
			url = withCursor(url, next)
		}
		w := f.get(url)
		if w.Code != http.StatusOK {
			f.t.Fatalf("GET %s 期望 200，实际 %d: %s", url, w.Code, w.Body.String())
		}
		var res post.MyCommentsListView
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			f.t.Fatal(err)
		}
		all = append(all, res.Items...)
		pages++
		if res.Next == "" {
			return all, pages
		}
		next = res.Next
		if pages > 20 {
			f.t.Fatal("分页未收敛，疑似游标循环")
		}
	}
}

func assertIDsEqual(t *testing.T, label string, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s 条数不符：got=%v want=%v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s 第 %d 项不符：got=%v want=%v", label, i, got, want)
		}
	}
}

func TestMyInteractions_Reactions(t *testing.T) {
	f := newMyInteractionsFixture(t)
	ctx := context.Background()

	// 1. 未登录 401（两个端点）
	f.uid = 0
	for _, p := range []string{"/posts/me/reactions", "/posts/me/comments"} {
		if w := f.get(p); w.Code != http.StatusUnauthorized {
			t.Fatalf("未登录 GET %s 期望 401，实际 %d: %s", p, w.Code, w.Body.String())
		}
	}
	f.uid = 300

	// 2. type 参数校验
	for _, raw := range []string{"type=bogus", "type=post", "type=like,favorite"} {
		w := f.get("/posts/me/reactions?" + raw)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s 期望 400，实际 %d: %s", raw, w.Code, w.Body.String())
		}
		errBody := f.decodeError(w)
		if errBody["code"] != "validation_failed" || !strings.Contains(errBody["message"].(string), "type") {
			t.Fatalf("%s 错误码/中文提示不符：%s", raw, w.Body.String())
		}
	}
	if w := f.get("/posts/me/reactions?cursor=not-a-cursor"); w.Code != http.StatusBadRequest {
		t.Fatalf("非法游标期望 400，实际 %d: %s", w.Code, w.Body.String())
	} else if errBody := f.decodeError(w); errBody["code"] != "invalid_cursor" {
		t.Fatalf("非法游标错误码应为 invalid_cursor，实际 %s", w.Body.String())
	}
	if w := f.get("/posts/me/reactions?limit=abc"); w.Code != http.StatusBadRequest {
		t.Fatalf("非法 limit 期望 400，实际 %d", w.Code)
	}

	// 3. like / favorite / all / 空 type 筛选（默认与 all、空串一致）
	wantFilters := []struct {
		path string
		want []int64
	}{
		{"/posts/me/reactions?type=like", f.likeIDs},
		{"/posts/me/reactions?type=favorite", f.favIDs},
		{"/posts/me/reactions?type=all", f.allIDs},
		{"/posts/me/reactions", f.allIDs},
		{"/posts/me/reactions?type=", f.allIDs},
	}
	for _, tc := range wantFilters {
		items, pages := f.collectReactionPages(tc.path)
		if pages != 1 {
			t.Fatalf("%s 默认页大小应一页装下：%d 页", tc.path, pages)
		}
		got := make([]int64, 0, len(items))
		for _, it := range items {
			got = append(got, it.ID)
		}
		assertIDsEqual(t, tc.path, got, tc.want)
	}

	// 4. 游标分页：limit=2 共 3 页（2/2/1），无重复无遗漏，顺序严格 (createdAt DESC, id DESC)
	items, pages := f.collectReactionPages("/posts/me/reactions?type=all&limit=2")
	if pages != 3 {
		t.Fatalf("5 条 limit=2 期望 3 页，实际 %d 页", pages)
	}
	if len(items) != len(f.allIDs) {
		t.Fatalf("翻页总条数不符：got=%d want=%d", len(items), len(f.allIDs))
	}
	seen := make(map[int64]bool)
	for i, it := range items {
		if seen[it.ID] {
			t.Fatalf("翻页出现重复 reaction id=%d", it.ID)
		}
		seen[it.ID] = true
		if it.ID != f.allIDs[i] {
			t.Fatalf("第 %d 项顺序不符：got=%d want=%d", i, it.ID, f.allIDs[i])
		}
		if i > 0 {
			prev, cur := items[i-1], it
			if prev.CreatedAt.Before(cur.CreatedAt) ||
				(prev.CreatedAt.Equal(cur.CreatedAt) && prev.ID < cur.ID) {
				t.Fatalf("排序违反 (createdAt DESC, id DESC)：%+v -> %+v", prev, cur)
			}
		}
		// 时间必须是 UTC RFC3339（以 Z 结尾）
		if !strings.HasSuffix(it.CreatedAt.UTC().Format(time.RFC3339), "Z") {
			t.Fatalf("createdAt 非 UTC RFC3339：%v", it.CreatedAt)
		}
		// 自己的匿名点赞不做匿名遮蔽（仅返回 id/type/createdAt/post）
		if it.Type != "like" && it.Type != "favorite" {
			t.Fatalf("type 取值非法：%q", it.Type)
		}
	}

	// 5. 帖子摘要字段（coverUrl、board、四维计数、软删帖已被排除）
	p1, err := ctxRepoFind(f.repo, ctx, f.p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	var foundP1AnonLike, foundP1Fav bool
	for _, it := range items {
		if it.Post.ID == p3ID(f) {
			t.Fatal("软删帖 p3 上的反应不应出现")
		}
		if it.Post.ID == f.p1.ID {
			if it.Post.CoverURL != "/posts/attachments/posts/cover1.jpg" {
				t.Fatalf("coverUrl 不符：%q", it.Post.CoverURL)
			}
			if it.Post.Board != string(post.BoardCourtyard) || it.Post.Title != "帖子一" {
				t.Fatalf("帖子摘要不符：%+v", it.Post)
			}
			if it.Post.LikeCount != p1.LikeCount || it.Post.FavoriteCount != p1.FavoriteCount ||
				it.Post.ReplyCount != p1.ReplyCount || it.Post.ClickCount != p1.ClickCount {
				t.Fatalf("四维计数与 posts 行不符：view=%+v post=%+v", it.Post, p1)
			}
			if it.Type == "like" {
				foundP1AnonLike = true
			}
			if it.Type == "favorite" {
				foundP1Fav = true
			}
		}
		if it.Post.ID == f.p2.ID && it.Post.CoverURL != "" {
			t.Fatalf("无附件帖子的 coverUrl 应为空串，实际 %q", it.Post.CoverURL)
		}
	}
	if !foundP1AnonLike || !foundP1Fav {
		t.Fatal("p1 的匿名点赞与实名收藏都应可见")
	}

	// 6. 原始 JSON 形状：items + 可选 next，无 Result 信封，camelCase
	w := f.get("/posts/me/reactions?type=like&limit=1")
	if w.Code != http.StatusOK {
		t.Fatalf("limit=1 期望 200，实际 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"next":`) {
		t.Fatalf("还有下一页时应带 next：%s", w.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, hasResult := raw["result"]; hasResult {
		t.Fatalf("不应有 Result 信封：%s", w.Body.String())
	}
	wLast := f.get("/posts/me/reactions?type=favorite&limit=2")
	if strings.Contains(wLast.Body.String(), `"next"`) {
		t.Fatalf("最后一页不应输出 next：%s", wLast.Body.String())
	}
}

func ctxRepoFind(repo *poststore.PostMemoryRepo, ctx context.Context, id int64) (*post.Post, error) {
	return repo.FindByID(ctx, id)
}

func p3ID(f *myInteractionsFixture) int64 { return f.posts[2].ID }

func TestMyInteractions_Comments(t *testing.T) {
	f := newMyInteractionsFixture(t)
	f.uid = 300

	// 非法游标 400
	if w := f.get("/posts/me/comments?cursor=!!!"); w.Code != http.StatusBadRequest {
		t.Fatalf("非法游标期望 400，实际 %d", w.Code)
	} else if errBody := f.decodeError(w); errBody["code"] != "invalid_cursor" {
		t.Fatalf("错误码应为 invalid_cursor，实际 %s", w.Body.String())
	}

	// 游标分页：3 条可见评论，limit=2 两页（2/1）
	items, pages := f.collectCommentPages("/posts/me/comments?limit=2")
	if pages != 2 || len(items) != 3 {
		t.Fatalf("期望 2 页共 3 条，实际 %d 页 %d 条", pages, len(items))
	}
	wantIDs := []int64{items[0].ID, items[1].ID, items[2].ID}
	seen := make(map[int64]bool)
	for i, it := range items {
		if seen[it.ID] {
			t.Fatalf("评论分页重复 id=%d", it.ID)
		}
		seen[it.ID] = true
		if i > 0 {
			prev := items[i-1]
			if prev.PublishedAt.Before(it.PublishedAt) ||
				(prev.PublishedAt.Equal(it.PublishedAt) && prev.ID < it.ID) {
				t.Fatalf("评论排序违反 (publishedAt DESC, id DESC)：%+v -> %+v", prev, it)
			}
		}
		if !it.IsMine {
			t.Fatalf("自己的评论 isMine 必须恒为 true：%+v", it)
		}
		if !strings.HasSuffix(it.PublishedAt.UTC().Format(time.RFC3339), "Z") {
			t.Fatalf("publishedAt 非 UTC RFC3339：%v", it.PublishedAt)
		}
		if it.Post.ID != it.PostID {
			t.Fatalf("post.id 与 postId 不一致：%+v", it)
		}
	}
	// c2（同刻 ID 更大）应排在 c1 前；软删帖评论与已删评论均被排除。
	if wantIDs[1] != f.c2.ID || wantIDs[2] != f.c1.ID {
		t.Fatalf("同刻评论应按 ID 倒序：got=%v want second=%d third=%d", wantIDs, f.c2.ID, f.c1.ID)
	}
	for _, it := range items {
		if it.Post.ID == p3ID(f) || it.Body == "待删的评论" || it.Body == "别人的评论" {
			t.Fatalf("软删帖/已删评论/他人评论不应出现：%+v", it)
		}
	}

	// 逐条验证 likeCount / likedByMe / parentReplyId / post 摘要
	byID := make(map[int64]post.MyCommentItemView, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	c1 := byID[f.c1.ID]
	if c1.LikeCount != 2 || !c1.LikedByMe || c1.ParentReplyID != 0 || c1.Body != "评论一" {
		t.Fatalf("c1 字段不符：%+v", c1)
	}
	if c1.Post.CoverURL != "/posts/attachments/posts/cover1.jpg" {
		t.Fatalf("c1 帖子封面不符：%+v", c1.Post)
	}
	c2 := byID[f.c2.ID]
	if c2.LikeCount != 1 || c2.LikedByMe || c2.ParentReplyID != f.c1.ID || c2.Body != "回复二" {
		t.Fatalf("c2 字段不符（评论收藏不应计入 likeCount）：%+v", c2)
	}
	var c3 *post.MyCommentItemView
	for i := range items {
		if items[i].Body == "评论三" {
			c3 = &items[i]
		}
	}
	if c3 == nil || c3.LikeCount != 0 || c3.LikedByMe || c3.PostID != f.p2.ID || c3.Post.CoverURL != "" {
		t.Fatalf("c3 字段不符：%+v", c3)
	}

	// 原始 JSON 字段形状（无 Result 信封，camelCase）
	w := f.get("/posts/me/comments?limit=1")
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, hasResult := raw["result"]; hasResult {
		t.Fatalf("不应有 Result 信封：%s", w.Body.String())
	}
	first := raw["items"].([]any)[0].(map[string]any)
	for _, key := range []string{"id", "postId", "parentReplyId", "body", "publishedAt", "likeCount", "likedByMe", "isMine", "post"} {
		if _, ok := first[key]; !ok {
			t.Fatalf("评论条目缺少字段 %q：%s", key, w.Body.String())
		}
	}
	pSummary := first["post"].(map[string]any)
	for _, key := range []string{"id", "title", "board", "coverUrl", "likeCount", "favoriteCount", "replyCount", "clickCount"} {
		if _, ok := pSummary[key]; !ok {
			t.Fatalf("post 摘要缺少字段 %q：%s", key, w.Body.String())
		}
	}
}
