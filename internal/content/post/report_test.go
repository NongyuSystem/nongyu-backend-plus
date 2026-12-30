package post_test

import (
	"net/http"
	"strings"
	"testing"

	"nongyu-backend-plus/internal/content/post"
)

// 本文件覆盖用户举报的两个会话端点：
//   POST /posts/:id/report
//   POST /posts/:id/replies/:replyId/report
//
// 关注点：鉴权、请求体/原因校验、目标存在性与软删、父帖归属（防跨帖举报）、
// 不能举报自己、重复举报幂等。

func TestReportPost_HTTPValidationAndIdempotency(t *testing.T) {
	r, _, _, _ := newEnv(t)
	pid := createPost(t, r, "7", "被举报的帖子")
	path := "/posts/" + itoa(pid) + "/report"

	// 未登录 → 401
	if code, _ := do(t, r, http.MethodPost, path, "", map[string]any{"reason": "垃圾广告"}); code != http.StatusUnauthorized {
		t.Fatalf("未登录举报应 401，得到 %d", code)
	}

	// 缺少 reason / 纯空白 reason → 400
	for _, body := range []map[string]any{
		nil,
		{"note": "没有原因"},
		{"reason": "   "},
	} {
		if code, _ := do(t, r, http.MethodPost, path, "9", body); code != http.StatusBadRequest {
			t.Fatalf("非法举报请求体 %v 应 400，得到 %d", body, code)
		}
	}

	// 正常举报 → 200 + status ok
	code, resp := do(t, r, http.MethodPost, path, "9", map[string]any{
		"reason": "垃圾广告", "note": "  重复刷屏  ",
	})
	if code != http.StatusOK || resp["status"] != "ok" {
		t.Fatalf("正常举报应 200/ok，得到 %d %v", code, resp)
	}

	// 重复举报同一帖子：幂等成功（不报错）
	code, resp = do(t, r, http.MethodPost, path, "9", map[string]any{"reason": "垃圾广告"})
	if code != http.StatusOK || resp["status"] != "ok" {
		t.Fatalf("重复举报应幂等 200/ok，得到 %d %v", code, resp)
	}

	// 原因超长（按字节校验，100 上限）→ 400
	if code, _ := do(t, r, http.MethodPost, path, "10", map[string]any{
		"reason": strings.Repeat("违", post.MaxReportReasonLen),
	}); code != http.StatusBadRequest {
		t.Fatalf("超长举报原因应 400，得到 %d", code)
	}
	// 补充说明超长（500 字节上限）→ 400
	if code, _ := do(t, r, http.MethodPost, path, "10", map[string]any{
		"reason": "其他违规", "note": strings.Repeat("a", post.MaxReportNoteLen+1),
	}); code != http.StatusBadRequest {
		t.Fatalf("超长补充说明应 400，得到 %d", code)
	}
}

func TestReportPost_TargetRules(t *testing.T) {
	r, _, _, _ := newEnv(t)
	pid := createPost(t, r, "7", "标题")

	// 不能举报自己的帖子
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/report", "7", map[string]any{"reason": "垃圾广告"}); code != http.StatusBadRequest {
		t.Fatalf("举报自己的帖子应 400，得到 %d", code)
	}
	// 不存在的帖子 → 404
	if code, _ := do(t, r, http.MethodPost, "/posts/99999/report", "9", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("举报不存在的帖子应 404，得到 %d", code)
	}
	// 非法帖子 id → 400
	if code, _ := do(t, r, http.MethodPost, "/posts/abc/report", "9", map[string]any{"reason": "垃圾广告"}); code != http.StatusBadRequest {
		t.Fatalf("非法帖子 id 应 400，得到 %d", code)
	}

	// 删除后的帖子不能再被举报（与详情一样按 not_found 处理）
	if code, _ := do(t, r, http.MethodDelete, "/posts/"+itoa(pid), "7", nil); code != http.StatusOK {
		t.Fatalf("删帖应 200，得到 %d", code)
	}
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/report", "9", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("举报已删帖应 404，得到 %d", code)
	}
}

func TestReportComment_HTTPRules(t *testing.T) {
	r, _, _, _ := newEnv(t)
	pid := createPost(t, r, "7", "帖子")
	code, body := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/replies", "9", map[string]any{"body": "一条评论"})
	if code != http.StatusCreated {
		t.Fatalf("创建评论失败：%d %v", code, body)
	}
	rid := int64(body["data"].(map[string]any)["id"].(float64))
	cpath := "/posts/" + itoa(pid) + "/replies/" + itoa(rid) + "/report"

	// 未登录 → 401
	if code, _ := do(t, r, http.MethodPost, cpath, "", map[string]any{"reason": "人身攻击"}); code != http.StatusUnauthorized {
		t.Fatalf("未登录举报评论应 401，得到 %d", code)
	}
	// 不能举报自己的评论
	if code, _ := do(t, r, http.MethodPost, cpath, "9", map[string]any{"reason": "人身攻击"}); code != http.StatusBadRequest {
		t.Fatalf("举报自己的评论应 400，得到 %d", code)
	}
	// 正常举报 + 幂等重复
	for i := 0; i < 2; i++ {
		code, resp := do(t, r, http.MethodPost, cpath, "11", map[string]any{"reason": "人身攻击", "note": "补充"})
		if code != http.StatusOK || resp["status"] != "ok" {
			t.Fatalf("第 %d 次举报评论应 200/ok，得到 %d %v", i+1, code, resp)
		}
	}

	// 跨帖伪造父资源：评论不属于 URL 里的帖子 → 404（不泄露评论存在性）
	pid2 := createPost(t, r, "7", "另一帖")
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid2)+"/replies/"+itoa(rid)+"/report", "11", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("跨帖举报评论应 404，得到 %d", code)
	}
	// 不存在的评论 → 404
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/replies/99999/report", "11", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("举报不存在评论应 404，得到 %d", code)
	}
	// 非法 replyId → 400
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/replies/abc/report", "11", map[string]any{"reason": "垃圾广告"}); code != http.StatusBadRequest {
		t.Fatalf("非法评论 id 应 400，得到 %d", code)
	}

	// 删除后的评论不能再被举报
	code, body = do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/replies", "9", map[string]any{"body": "将被删除"})
	if code != http.StatusCreated {
		t.Fatalf("创建第二条评论失败：%d %v", code, body)
	}
	rid2 := int64(body["data"].(map[string]any)["id"].(float64))
	if code, _ := do(t, r, http.MethodDelete, "/posts/"+itoa(pid)+"/replies/"+itoa(rid2), "9", nil); code != http.StatusOK {
		t.Fatalf("删除评论应 200，得到 %d", code)
	}
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid)+"/replies/"+itoa(rid2)+"/report", "11", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("举报已删评论应 404，得到 %d", code)
	}

	// 帖子被软删后，其下评论也不能再被举报（否则留下对不可见内容的举报）
	pid3 := createPost(t, r, "7", "将被删帖")
	code, body = do(t, r, http.MethodPost, "/posts/"+itoa(pid3)+"/replies", "9", map[string]any{"body": "评论"})
	if code != http.StatusCreated {
		t.Fatalf("创建评论失败：%d %v", code, body)
	}
	rid3 := int64(body["data"].(map[string]any)["id"].(float64))
	if code, _ := do(t, r, http.MethodDelete, "/posts/"+itoa(pid3), "7", nil); code != http.StatusOK {
		t.Fatalf("删帖应 200，得到 %d", code)
	}
	if code, _ := do(t, r, http.MethodPost, "/posts/"+itoa(pid3)+"/replies/"+itoa(rid3)+"/report", "11", map[string]any{"reason": "垃圾广告"}); code != http.StatusNotFound {
		t.Fatalf("举报已删帖下的评论应 404，得到 %d", code)
	}
}
