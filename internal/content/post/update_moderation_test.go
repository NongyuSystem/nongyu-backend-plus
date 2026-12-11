package post_test

// 编辑重跑审核的守护测试。
//
// ## 漏洞历史
//
// 机器审核只在 Create 里执行一次。Update 只校验长度/附件/detail，
// 从不重跑审核，也不因改动降级状态。于是：
//   1. 先发一句干净话拿到 published；
//   2. 24h 编辑窗口内把正文改成任意违规内容；
//   3. 全程没有机器/真人复核，改动直接对全站可见。
//
// 审核因此形同虚设。
//
// ## 修复后的语义
//
//   - 标题或正文**真的变了**才重跑审核（改附件/detail 不重跑）；
//   - 命中 → 降为 pending（无论原来是什么状态）；
//   - 未命中 → **不改** status（避免「改个错别字就把待审帖自动放行」）；
//   - 已发布 → 待审时从信息流下架。
//
// 用 post_test 外部包：需要 import store 造内存仓储，而 store 已 import post。

import (
	"context"
	"net/http"
	"testing"
	"time"

	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
)

// pendingSvcEnv 造一个「带审核器」的测试环境。
//
// 与 newEnv 的区别：显式注入 TrieModerator，才能验证审核行为。
// newEnv 的 Service 没有审核器（moderator 为 nil = 全部放行）。
func pendingSvcEnv(t *testing.T) (*post.Service, *store.PostMemoryRepo) {
	t.Helper()
	repo := store.NewPostMemoryRepo(func() time.Time { return t0 })
	svc := post.New(post.Options{
		Repo:        repo,
		Clock:       fixedClock{now: t0},
		DetailRules: store.NewSeedDetailRules(),
	})
	svc.BindModerator(post.NewTrieModerator([]string{"敏感词"}))
	return svc, repo
}

// 已发布的帖改成违规内容 → 降为待审，且公开列表看不到。
func TestUpdate_ReModeratesAndDowngrades(t *testing.T) {
	svc, _ := pendingSvcEnv(t)
	ctx := context.Background()

	p := createThroughSvc(t, svc, 1001, "正常标题", "正常正文")
	if p.Status != post.StatusPublished {
		t.Fatalf("初始应为 published，实际 %s", p.Status)
	}

	bad := "这里包含敏感词"
	got, err := svc.Update(ctx, 1001, p.ID, post.UpdateInput{Body: &bad})
	if err != nil {
		t.Fatalf("编辑失败：%v", err)
	}
	if got.Status != post.StatusPending {
		t.Fatalf("改成违规内容后应降为 pending，实际 %s", got.Status)
	}

	// 公开列表看不到。
	list, err := svc.List(ctx, post.BoardCourtyard, 0, post.PageCursor{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("降级后公开列表不该有这条，实际 %d 条", len(list.Items))
	}
}

// 待审帖改成干净内容**不会**自动放行（必须人工审核）。
//
// 防「修得过头」：如果未命中时把 status 改成 published，
// 作者就能靠「改一个字」绕过人工审核。
func TestUpdate_DoesNotAutoPublishPending(t *testing.T) {
	svc, _ := pendingSvcEnv(t)
	ctx := context.Background()

	p := createThroughSvc(t, svc, 1001, "标题", "含敏感词的正文")
	if p.Status != post.StatusPending {
		t.Fatalf("含敏感词应转待审，实际 %s", p.Status)
	}

	clean := "改成了干净的正文"
	got, err := svc.Update(ctx, 1001, p.ID, post.UpdateInput{Body: &clean})
	if err != nil {
		t.Fatalf("编辑失败：%v", err)
	}
	if got.Status != post.StatusPending {
		t.Fatalf("待审帖改成干净内容后应仍为 pending（等人工审核），实际 %s", got.Status)
	}
}

// 干净内容改成干净内容：状态不变。
func TestUpdate_CleanToCleanKeepsPublished(t *testing.T) {
	svc, _ := pendingSvcEnv(t)
	ctx := context.Background()

	p := createThroughSvc(t, svc, 1001, "正常标题", "正常正文")
	body := "改过的正常正文"
	got, err := svc.Update(ctx, 1001, p.ID, post.UpdateInput{Body: &body})
	if err != nil {
		t.Fatalf("编辑失败：%v", err)
	}
	if got.Status != post.StatusPublished {
		t.Fatalf("干净改成干净应保持 published，实际 %s", got.Status)
	}
}

// 无审核器时编辑照常工作，不 panic。
func TestUpdate_NoModeratorStillWorks(t *testing.T) {
	repo := store.NewPostMemoryRepo(func() time.Time { return t0 })
	svc := post.New(post.Options{
		Repo: repo, Clock: fixedClock{now: t0},
		DetailRules: store.NewSeedDetailRules(),
	})
	ctx := context.Background()

	p := createThroughSvc(t, svc, 1001, "标题", "正文")
	body := "新正文"
	got, err := svc.Update(ctx, 1001, p.ID, post.UpdateInput{Body: &body})
	if err != nil {
		t.Fatalf("编辑失败：%v", err)
	}
	if got.Status != post.StatusPublished {
		t.Fatalf("无审核器时应保持 published，实际 %s", got.Status)
	}
}

// createThroughSvc 通过 Service.Create 发一条帖。
func createThroughSvc(t *testing.T, svc *post.Service, authorID int64, title, body string) *post.Post {
	t.Helper()
	p, err := svc.Create(context.Background(), authorID, post.CreateInput{
		Board: string(post.BoardCourtyard), Title: title, Body: body,
	})
	if err != nil {
		t.Fatalf("发帖失败：%v", err)
	}
	return p
}

// 编译期确认：测试用到的 HTTP 常量存在（避免 import 未用）。
var _ = http.MethodPost
