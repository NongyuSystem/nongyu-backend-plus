package post_test

// 审核放行/拒绝的端到端测试（走真实 HTTP 端点）。
//
// 用 post_test 外部包而不是 post 包内：需要 import store 造内存仓储，
// 而 store 已 import post——包内测试会形成循环依赖。
//
// 三个不变量：
//  1. 放行后公开列表能看到
//  2. 拒绝后公开列表看不到，但作者「我的帖子」能看到
//  3. 重复放行幂等

import (
	"context"
	"net/http"
	"testing"

	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
)

// seedPendingViaRepo 直接往内存仓储写一条待审帖，返回 id。
//
// 不走发帖端点：待审状态由机器审核产生，测试里不该依赖词库内容
// （否则词库一改测试就红）。
func seedPendingViaRepo(t *testing.T, repo *store.PostMemoryRepo) int64 {
	t.Helper()
	p := &post.Post{
		Board: post.BoardCourtyard, Title: "待审帖", Body: "内容",
		AuthorID: 1001, Status: post.StatusPending,
	}
	if err := repo.Create(context.Background(), p); err != nil {
		t.Fatalf("造待审帖失败：%v", err)
	}
	return p.ID
}

// itemsOf 从列表响应里取 items 长度。
//
// 列表响应是扁平的 {items, next}，没有 data 包裹——与本仓其它列表端点一致。
func itemsOf(body map[string]any) int {
	items, ok := body["items"].([]any)
	if !ok {
		return 0
	}
	return len(items)
}

// 放行后公开列表可见。
func TestModerate_ApproveMakesVisible(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	id := seedPendingViaRepo(t, repo)

	// 放行前：公开列表看不到。
	code, body := do(t, r, http.MethodGet, "/posts?board=courtyard", "", nil)
	if code != http.StatusOK {
		t.Fatalf("列表失败：%d", code)
	}
	if itemsOf(body) != 0 {
		t.Fatal("待审帖不该出现在公开列表")
	}

	// 放行。
	code, body = do(t, r, http.MethodPost, "/admin/posts/"+itoa(id)+"/approve", "", nil)
	if code != http.StatusOK {
		t.Fatalf("放行失败：%d %v", code, body)
	}
	if body["status"] != post.StatusPublished {
		t.Fatalf("放行后状态应为 published，实际 %v", body["status"])
	}

	// 放行后：公开列表可见。
	code, body = do(t, r, http.MethodGet, "/posts?board=courtyard", "", nil)
	if code != http.StatusOK {
		t.Fatalf("列表失败：%d", code)
	}
	if itemsOf(body) != 1 {
		t.Fatalf("放行后公开列表应可见 1 条，实际 %d", itemsOf(body))
	}
}

// 拒绝后公开看不到，但作者能在「我的帖子」看到。
func TestModerate_RejectHidesButAuthorSees(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	id := seedPendingViaRepo(t, repo)

	code, body := do(t, r, http.MethodPost, "/admin/posts/"+itoa(id)+"/reject", "", nil)
	if code != http.StatusOK {
		t.Fatalf("拒绝失败：%d %v", code, body)
	}
	if body["status"] != post.StatusRejected {
		t.Fatalf("拒绝后状态应为 rejected，实际 %v", body["status"])
	}

	// 公开列表看不到。
	code, body = do(t, r, http.MethodGet, "/posts?board=courtyard", "", nil)
	if code != http.StatusOK {
		t.Fatalf("列表失败：%d", code)
	}
	if itemsOf(body) != 0 {
		t.Fatal("被拒的帖不该出现在公开列表")
	}

	// 作者「我的帖子」能看到（需求明确要求）。
	code, body = do(t, r, http.MethodGet, "/posts?mine=true&board=courtyard", "1001", nil)
	if code != http.StatusOK {
		t.Fatalf("我的帖子失败：%d", code)
	}
	if itemsOf(body) != 1 {
		t.Fatalf("作者应能在我的帖子看到被拒的帖，实际 %d 条", itemsOf(body))
	}
}

// 重复放行幂等（不报错）。
func TestModerate_ApproveTwiceIsOK(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	id := seedPendingViaRepo(t, repo)

	for i := 0; i < 2; i++ {
		code, body := do(t, r, http.MethodPost, "/admin/posts/"+itoa(id)+"/approve", "", nil)
		if code != http.StatusOK {
			t.Fatalf("第 %d 次放行应成功，实际 %d %v", i+1, code, body)
		}
	}
}

// 不存在的帖返回 404。
func TestModerate_NotFound(t *testing.T) {
	r, _, _, _ := newEnv(t)
	code, _ := do(t, r, http.MethodPost, "/admin/posts/999999/approve", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("不存在的帖应 404，实际 %d", code)
	}
}
