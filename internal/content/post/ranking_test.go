package post_test

import (
	"context"
	"encoding/base64"
	"math"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
	"nongyu-backend-plus/internal/platform"
)

// ---------- 排序枚举与热度游标纯函数测试 ----------

func TestParseSortOrder(t *testing.T) {
	cases := []struct {
		raw  string
		want post.SortOrder
		ok   bool
	}{
		{"", post.SortHot, true},
		{"hot", post.SortHot, true},
		{"latest", post.SortLatest, true},
		{"HOT", "", false},
		{"popular", "", false},
	}
	for _, tc := range cases {
		got, ok := post.ParseSortOrder(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ParseSortOrder(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestHotCursor_EncodeDecodeAndOrder(t *testing.T) {
	// 零值判定
	if !(post.HotCursor{}).Zero() {
		t.Fatal("零值 HotCursor.Zero() 应为 true")
	}
	// 空串解码返回零值
	zero, err := post.DecodeHotCursor("")
	if err != nil || !zero.Zero() {
		t.Fatalf("空游标应返回零值，得到 (%+v, %v)", zero, err)
	}

	// 无损往返（含高精度 float64）
	orig := post.HotCursor{
		HotScore:    1.2345678901234567,
		PublishedAt: t0.Add(123456 * time.Nanosecond),
		ID:          42,
	}
	enc := post.EncodeHotCursor(orig)
	dec, err := post.DecodeHotCursor(enc)
	if err != nil {
		t.Fatalf("DecodeHotCursor 失败：%v", err)
	}
	if math.Float64bits(dec.HotScore) != math.Float64bits(orig.HotScore) {
		t.Fatalf("HotScore 位模式不一致：%x vs %x", math.Float64bits(dec.HotScore), math.Float64bits(orig.HotScore))
	}
	if !dec.PublishedAt.Equal(orig.PublishedAt) || dec.ID != orig.ID {
		t.Fatalf("游标字段不一致：got %+v, want %+v", dec, orig)
	}

	// 非法游标应返回 CodeInvalidCursor
	nanRaw := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatUint(math.Float64bits(math.NaN()), 10) + "|100|1"))
	infRaw := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatUint(math.Float64bits(math.Inf(1)), 10) + "|100|1"))
	badRaw := base64.RawURLEncoding.EncodeToString([]byte("only|two"))
	for _, raw := range []string{"!!!bad!!!", nanRaw, infRaw, badRaw} {
		_, err := post.DecodeHotCursor(raw)
		code, ok := apperr.CodeOf(err)
		if !ok || code != apperr.CodeInvalidCursor {
			t.Fatalf("非法游标 %q 应返回 CodeInvalidCursor，实际 %v", raw, err)
		}
	}

	// 排序与游标比较：HotScore DESC -> PublishedAt DESC -> ID DESC
	a := &post.Post{ID: 1, HotScore: 2.0, PublishedAt: t0}
	b := &post.Post{ID: 3, HotScore: 1.0, PublishedAt: t0.Add(time.Hour)}
	c := &post.Post{ID: 2, HotScore: 1.0, PublishedAt: t0.Add(time.Hour)}
	d := &post.Post{ID: 9, HotScore: 1.0, PublishedAt: t0}

	if !post.LessForHotOrder(a, b) || post.LessForHotOrder(b, a) {
		t.Fatal("HotScore 高者应排前")
	}
	if !post.LessForHotOrder(b, c) || post.LessForHotOrder(c, b) {
		t.Fatal("同分同刻 ID 大者应排前")
	}
	if !post.LessForHotOrder(c, d) || post.LessForHotOrder(d, c) {
		t.Fatal("同分 PublishedAt 晚者应排前")
	}
	curB := post.HotCursor{HotScore: b.HotScore, PublishedAt: b.PublishedAt, ID: b.ID}
	if post.AfterHotCursor(a, curB) || post.AfterHotCursor(b, curB) {
		t.Fatal("a 和 b 不应排在 curB 之后")
	}
	if !post.AfterHotCursor(c, curB) || !post.AfterHotCursor(d, curB) {
		t.Fatal("c 和 d 应排在 curB 之后")
	}
}

// ---------- 点击防刷假件 ----------

type fakeClickDedup struct {
	mu      sync.Mutex
	seen    map[string]bool
	lastKey string
	lastTTL time.Duration
}

func newFakeClickDedup() *fakeClickDedup {
	return &fakeClickDedup{seen: map[string]bool{}}
}

func (f *fakeClickDedup) AllowClick(_ context.Context, key string, ttl time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastKey = key
	f.lastTTL = ttl
	if f.seen[key] {
		return false
	}
	f.seen[key] = true
	return true
}

func newEnvWithOpts(t *testing.T, nowFn func() time.Time, dedup post.ClickDedup, cache post.Cache) (*gin.Engine, *post.Service, *store.PostMemoryRepo) {
	t.Helper()
	if nowFn == nil {
		nowFn = func() time.Time { return t0 }
	}
	repo := store.NewPostMemoryRepo(nowFn)
	svc := post.New(post.Options{
		Repo:        repo,
		Clock:       funcClock{fn: nowFn},
		ObjectStore: platform.NewMemoryObjectStore(),
		DetailRules: store.NewSeedDetailRules(),
		ClickDedup:  dedup,
		Cache:       cache,
	})
	uidOf := func(c *gin.Context) (int64, bool) {
		raw := c.GetHeader("X-Test-UID")
		if raw == "" {
			return 0, false
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	}
	r := gin.New()
	post.RegisterPublic(r, svc, uidOf)
	post.RegisterSession(r, svc, uidOf)
	post.RegisterReviewQueries(r, svc, uidOf)
	post.RegisterAdmin(r, svc)
	return r, svc, repo
}

// ---------- 点击端点、防刷、公开视图计数与 FeedMetricsHook ----------

func TestClickEndpoint_DedupAndPublicCounts(t *testing.T) {
	dedup := newFakeClickDedup()
	r, svc, _ := newEnvWithOpts(t, nil, dedup, newMapCache())

	type metricEvent struct {
		postID int64
		m      content.Metrics
	}
	var events []metricEvent
	svc.SetFeedMetricsHook(func(_ context.Context, postID int64, m content.Metrics) {
		events = append(events, metricEvent{postID: postID, m: m})
	})

	id := createPost(t, r, "7", "热帖")
	p := "/posts/" + strconv.FormatInt(id, 10)

	// 未登录点击 → 401
	if code, _ := do(t, r, http.MethodPost, p+"/click", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("未登录点击应 401，得到 %d", code)
	}
	// 不存在的帖子 → 404
	if code, _ := do(t, r, http.MethodPost, "/posts/99999/click", "8", nil); code != http.StatusNotFound {
		t.Fatalf("不存在的帖子点击应 404，得到 %d", code)
	}

	// 用户 8 首次点击：counted=true
	code, body := do(t, r, http.MethodPost, p+"/click", "8", nil)
	if code != http.StatusOK || body["counted"] != true {
		t.Fatalf("首次点击应 200 counted=true，得到 %d %v", code, body)
	}
	if dedup.lastKey != "post:click:"+strconv.FormatInt(id, 10)+":8" || dedup.lastTTL != 10*time.Minute {
		t.Fatalf("防刷 key/ttl 不符：key=%q ttl=%v", dedup.lastKey, dedup.lastTTL)
	}

	// 用户 8 再次点击：被防刷拦截 counted=false
	code, body = do(t, r, http.MethodPost, p+"/click", "8", nil)
	if code != http.StatusOK || body["counted"] != false {
		t.Fatalf("重复点击应 200 counted=false，得到 %d %v", code, body)
	}

	// 用户 9 点击：counted=true
	code, body = do(t, r, http.MethodPost, p+"/click", "9", nil)
	if code != http.StatusOK || body["counted"] != true {
		t.Fatalf("另一用户点击应 200 counted=true，得到 %d %v", code, body)
	}

	// 点赞、收藏、回复、删回复，验证 publicView 计数且不透出 hotScore
	do(t, r, http.MethodPost, p+"/like", "8", nil)
	do(t, r, http.MethodPost, p+"/like", "8", nil) // 幂等不加计数，不触发 hook
	do(t, r, http.MethodPost, p+"/favorite", "9", nil)
	_, rb := do(t, r, http.MethodPost, p+"/replies", "8", map[string]any{"body": "r1"})
	replyID := int64(rb["data"].(map[string]any)["id"].(float64))

	// 查详情确认四维计数与不透出 hotScore
	code, detail := do(t, r, http.MethodGet, p, "8", nil)
	if code != http.StatusOK {
		t.Fatalf("查详情失败：%d", code)
	}
	data := detail["data"].(map[string]any)
	if data["clickCount"] != float64(2) || data["likeCount"] != float64(1) ||
		data["favoriteCount"] != float64(1) || data["replyCount"] != float64(1) {
		t.Fatalf("互动计数不符：%v", data)
	}
	if _, has := data["hotScore"]; has {
		t.Fatal("publicView 不得透出 hotScore")
	}

	// 取消点赞 + 删评论 → 计数归零
	do(t, r, http.MethodDelete, p+"/like", "8", nil)
	do(t, r, http.MethodDelete, p+"/replies/"+strconv.FormatInt(replyID, 10), "8", nil)

	_, detail = do(t, r, http.MethodGet, p, "8", nil)
	data = detail["data"].(map[string]any)
	if data["likeCount"] != float64(0) || data["replyCount"] != float64(0) {
		t.Fatalf("取消点赞与删评论后计数应递减：%v", data)
	}

	// FeedMetricsHook 触发次数：2 次有效点击 + 1 点赞 + 1 收藏 + 1 评论 + 1 取消点赞 + 1 删评论 = 7 次
	if len(events) != 7 {
		t.Fatalf("FeedMetricsHook 应触发 7 次，实际 %d 次：%v", len(events), events)
	}
	last := events[len(events)-1]
	wantLast := content.Metrics{Clicks: 2, Likes: 0, Favorites: 1, Replies: 0}
	if last.postID != id || last.m != wantLast {
		t.Fatalf("末次 FeedMetricsHook = (%d, %+v), want (%d, %+v)", last.postID, last.m, id, wantLast)
	}
}

func TestFeedMetricsHook_PanicRecovered(t *testing.T) {
	r, svc, _ := newEnvWithOpts(t, nil, nil, nil)
	svc.SetFeedMetricsHook(func(_ context.Context, _ int64, _ content.Metrics) {
		panic("boom")
	})
	id := createPost(t, r, "7", "t")
	p := "/posts/" + strconv.FormatInt(id, 10)
	if code, body := do(t, r, http.MethodPost, p+"/click", "8", nil); code != http.StatusOK || body["counted"] != true {
		t.Fatalf("钩子 panic 不应阻断主流程：%d %v", code, body)
	}
}

// ---------- GET /posts 排序（默认 hot / latest / 非法 sort）与定时重算 ----------

func TestList_SortHotDefault_SortLatest_AndRecompute(t *testing.T) {
	now := t0
	r, svc, _ := newEnvWithOpts(t, func() time.Time { return now }, nil, newMapCache())

	// t0 发旧帖 A，t0+1h 发新帖 B
	idA := createPost(t, r, "7", "旧帖A")
	now = t0.Add(time.Hour)
	idB := createPost(t, r, "7", "新帖B")

	// 未知 sort 返回 400
	if code, body := do(t, r, http.MethodGet, "/posts?sort=unknown", "", nil); code != http.StatusBadRequest {
		t.Fatalf("未知 sort 应 400，得到 %d %v", code, body)
	}

	// 0 互动时：默认 sort=hot 与 sort=latest 都是 B 在 A 前
	_, bodyHot := do(t, r, http.MethodGet, "/posts", "", nil)
	itemsHot := bodyHot["items"].([]any)
	if int64(itemsHot[0].(map[string]any)["id"].(float64)) != idB {
		t.Fatalf("0 互动时新帖 B 应排在旧帖 A 前：%v", itemsHot)
	}

	// 给旧帖 A 大量互动（收藏 + 点赞 + 评论），使其热度反超新帖 B
	pA := "/posts/" + strconv.FormatInt(idA, 10)
	do(t, r, http.MethodPost, pA+"/favorite", "8", nil)
	do(t, r, http.MethodPost, pA+"/like", "8", nil)
	do(t, r, http.MethodPost, pA+"/replies", "8", map[string]any{"body": "顶"})

	// 默认 GET /posts（sort=hot）：旧帖 A 排第一
	_, bodyHot = do(t, r, http.MethodGet, "/posts", "", nil)
	itemsHot = bodyHot["items"].([]any)
	if int64(itemsHot[0].(map[string]any)["id"].(float64)) != idA {
		t.Fatalf("高互动旧帖 A 在默认 hot 排序下应排第一：%v", itemsHot)
	}

	// GET /posts?sort=latest：新帖 B 仍排第一
	_, bodyLatest := do(t, r, http.MethodGet, "/posts?sort=latest", "", nil)
	itemsLatest := bodyLatest["items"].([]any)
	if int64(itemsLatest[0].(map[string]any)["id"].(float64)) != idB {
		t.Fatalf("sort=latest 下新帖 B 应排第一：%v", itemsLatest)
	}

	// 时间推进 10 天后调用 RecomputeHotScores(30d)
	beforeA, _ := svc.FindPost(context.Background(), idA)
	now = t0.Add(10 * 24 * time.Hour)
	updated, err := svc.RecomputeHotScores(context.Background(), 30*24*time.Hour)
	if err != nil {
		t.Fatalf("RecomputeHotScores 失败：%v", err)
	}
	if updated != 2 {
		t.Fatalf("应更新 2 条帖子，实际 %d", updated)
	}
	afterA, _ := svc.FindPost(context.Background(), idA)
	if !(afterA.HotScore < beforeA.HotScore) {
		t.Fatalf("10 天后重算热度分应衰减：before=%v after=%v", beforeA.HotScore, afterA.HotScore)
	}

	// 窗口外不再更新：再推进 40 天，window=30d 应更新 0 条
	now = t0.Add(50 * 24 * time.Hour)
	updated, err = svc.RecomputeHotScores(context.Background(), 30*24*time.Hour)
	if err != nil {
		t.Fatalf("RecomputeHotScores(超窗) 失败：%v", err)
	}
	if updated != 0 {
		t.Fatalf("超过 30d 窗口应更新 0 条，实际 %d", updated)
	}
}

func TestList_HotAndLatestCursorPagination(t *testing.T) {
	r, _, _ := newEnvWithOpts(t, nil, nil, nil)
	for i := 0; i < 5; i++ {
		id := createPost(t, r, "7", "p"+strconv.Itoa(i))
		if i%2 == 0 {
			do(t, r, http.MethodPost, "/posts/"+strconv.FormatInt(id, 10)+"/like", "8", nil)
		}
	}

	for _, sortParam := range []string{"", "hot", "latest"} {
		seen := map[int64]bool{}
		cursor := ""
		for page := 0; page < 10; page++ {
			path := "/posts?limit=2"
			if sortParam != "" {
				path += "&sort=" + sortParam
			}
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			code, body := do(t, r, http.MethodGet, path, "", nil)
			if code != http.StatusOK {
				t.Fatalf("sort=%q 第 %d 页失败：%d %v", sortParam, page, code, body)
			}
			items, _ := body["items"].([]any)
			for _, it := range items {
				id := int64(it.(map[string]any)["id"].(float64))
				if seen[id] {
					t.Fatalf("sort=%q 翻页重复 id=%d", sortParam, id)
				}
				seen[id] = true
			}
			next, _ := body["next"].(string)
			if next == "" {
				break
			}
			cursor = next
		}
		if len(seen) != 5 {
			t.Fatalf("sort=%q 应翻到 5 条，实际 %d", sortParam, len(seen))
		}
	}
}
