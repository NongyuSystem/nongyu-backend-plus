package post_test

// 管理端按状态筛选的守护测试。
//
// 重点：
//  1. 筛选真的生效（只返回该状态的帖）
//  2. 不传 status 时回退到全量（不破坏既有行为）
//  3. 非法 status 要报错，而不是静默返回空列表
//  4. **读者侧不受影响**：加了这个参数后 /posts 仍然看不到待审帖

import (
	"context"
	"net/http"
	"testing"

	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
)

// seedPostWithStatus 造一条指定状态的帖。
func seedPostWithStatus(t *testing.T, repo *store.PostMemoryRepo, title, status string, authorID int64) int64 {
	t.Helper()
	p := &post.Post{
		Board: post.BoardCourtyard, Title: title, Body: "内容",
		AuthorID: authorID, Status: status,
	}
	if err := repo.Create(context.Background(), p); err != nil {
		t.Fatalf("造帖失败：%v", err)
	}
	return p.ID
}

// seedMixed 造三种状态各一条。
func seedMixed(t *testing.T, repo *store.PostMemoryRepo) {
	t.Helper()
	seedPostWithStatus(t, repo, "已发布帖", post.StatusPublished, 1001)
	seedPostWithStatus(t, repo, "待审帖", post.StatusPending, 1002)
	seedPostWithStatus(t, repo, "已拒帖", post.StatusRejected, 1003)
}

// status=pending 只返回待审帖。
func TestAdminList_FilterByPending(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedMixed(t, repo)

	code, body := do(t, r, http.MethodGet, "/admin/posts?status=pending", "", nil)
	if code != http.StatusOK {
		t.Fatalf("请求失败：%d %v", code, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("status=pending 应只返回 1 条，实际 %d", len(items))
	}
	first := items[0].(map[string]any)
	if first["title"] != "待审帖" {
		t.Fatalf("返回的应是待审帖，实际 %v", first["title"])
	}
}

// status=published 只返回已发布。
func TestAdminList_FilterByPublished(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedMixed(t, repo)

	code, body := do(t, r, http.MethodGet, "/admin/posts?status=published", "", nil)
	if code != http.StatusOK {
		t.Fatalf("请求失败：%d", code)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("status=published 应只返回 1 条，实际 %d", len(items))
	}
}

// 不传 status 返回全量（既有行为不变）。
func TestAdminList_NoStatusReturnsAll(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedMixed(t, repo)

	code, body := do(t, r, http.MethodGet, "/admin/posts", "", nil)
	if code != http.StatusOK {
		t.Fatalf("请求失败：%d", code)
	}
	items, _ := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("不传 status 应返回全部 3 条，实际 %d", len(items))
	}
}

// 非法 status 要报错，不能静默返回空列表。
func TestAdminList_InvalidStatusRejected(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedMixed(t, repo)

	code, body := do(t, r, http.MethodGet, "/admin/posts?status=bogus", "", nil)
	if code == http.StatusOK {
		t.Fatalf("非法 status 不该返回 200，实际返回 %v", body)
	}
	// 应该是参数校验错误（400 量级），不是 500。
	if code >= 500 {
		t.Fatalf("非法参数不该是服务端错误，实际 %d", code)
	}
}

// **读者侧不受影响**：/posts 仍然看不到待审帖。
//
// 这条是回归守卫：给 ListAll 加 status 参数时，很容易顺手把
// List 也改成转调 ListAll，那样空 board 就会把待审帖漏给读者。
func TestAdminList_ReaderSideStillHidesPending(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedMixed(t, repo)

	code, body := do(t, r, http.MethodGet, "/posts?board=courtyard", "", nil)
	if code != http.StatusOK {
		t.Fatalf("请求失败：%d", code)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("读者侧应只看到 1 条已发布帖，实际 %d", len(items))
	}
	first := items[0].(map[string]any)
	if first["title"] != "已发布帖" {
		t.Fatalf("读者应只看到已发布帖，实际 %v", first["title"])
	}
}

// 空状态（历史数据）按 published 处理，能被 status=published 筛到。
func TestAdminList_EmptyStatusTreatedAsPublished(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	seedPostWithStatus(t, repo, "老帖", "", 1001)

	code, body := do(t, r, http.MethodGet, "/admin/posts?status=published", "", nil)
	if code != http.StatusOK {
		t.Fatalf("请求失败：%d", code)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("空状态的帖应按已发布被筛到，实际 %d 条", len(items))
	}
}
