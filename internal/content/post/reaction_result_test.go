package post_test

import (
	"net/http"
	"strconv"
	"testing"
)

// TestPostReactionResponse_Counts 点赞/收藏写接口回传最新计数与自己的反应状态，
// 幂等重复操作不重复计数，取消后计数回退，前端无需再拉详情或乐观更新。
func TestPostReactionResponse_Counts(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postID := createPost(t, r, "7", "互动计数")
	base := "/posts/" + strconv.FormatInt(postID, 10)

	// 用户 8 点赞：likeCount=1，likedByMe=true。
	code, body := do(t, r, http.MethodPost, base+"/like", "8", nil)
	if code != http.StatusOK {
		t.Fatalf("点赞失败：%d %v", code, body)
	}
	assertReactionView(t, body, 1, 0, true, false)

	// 用户 9 收藏：likeCount 仍为 1，favoriteCount=1，收藏者 favoritedByMe=true。
	code, body = do(t, r, http.MethodPost, base+"/favorite", "9", nil)
	if code != http.StatusOK {
		t.Fatalf("收藏失败：%d %v", code, body)
	}
	assertReactionView(t, body, 1, 1, false, true)

	// 用户 8 重复点赞：幂等，计数不变。
	code, body = do(t, r, http.MethodPost, base+"/like", "8", nil)
	if code != http.StatusOK {
		t.Fatalf("重复点赞失败：%d %v", code, body)
	}
	assertReactionView(t, body, 1, 1, true, false)

	// 用户 8 取消点赞：计数回退，likedByMe=false。
	code, body = do(t, r, http.MethodDelete, base+"/like", "8", nil)
	if code != http.StatusOK {
		t.Fatalf("取消点赞失败：%d %v", code, body)
	}
	assertReactionView(t, body, 0, 1, false, false)
}

func assertReactionView(t *testing.T, body map[string]any, likes, favorites int, liked, favorited bool) {
	t.Helper()
	if body["status"] != "ok" {
		t.Fatalf("status = %v，期望 ok", body["status"])
	}
	if got := int(body["likeCount"].(float64)); got != likes {
		t.Fatalf("likeCount = %d，期望 %d（body=%v）", got, likes, body)
	}
	if got := int(body["favoriteCount"].(float64)); got != favorites {
		t.Fatalf("favoriteCount = %d，期望 %d（body=%v）", got, favorites, body)
	}
	if got := body["likedByMe"]; got != liked {
		t.Fatalf("likedByMe = %v，期望 %v", got, liked)
	}
	if got := body["favoritedByMe"]; got != favorited {
		t.Fatalf("favoritedByMe = %v，期望 %v", got, favorited)
	}
}

// TestCommentLikeResponse_Counts 评论点赞写接口回传该评论最新点赞数与 likedByMe。
func TestCommentLikeResponse_Counts(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postID := createPost(t, r, "7", "评论互动计数")
	_, body := addReply(t, r, postID, "8", 0, "一条评论")
	replyID := replyIDOf(t, body)
	path := "/posts/" + strconv.FormatInt(postID, 10) + "/replies/" + strconv.FormatInt(replyID, 10) + "/like"

	code, body := do(t, r, http.MethodPost, path, "10", nil)
	if code != http.StatusOK {
		t.Fatalf("评论点赞失败：%d %v", code, body)
	}
	if body["status"] != "ok" || int(body["likeCount"].(float64)) != 1 || body["likedByMe"] != true {
		t.Fatalf("评论点赞响应 = %v，期望 likeCount=1 likedByMe=true", body)
	}

	// 重复点赞幂等，计数不变。
	_, body = do(t, r, http.MethodPost, path, "10", nil)
	if int(body["likeCount"].(float64)) != 1 {
		t.Fatalf("重复点赞后 likeCount = %v，期望 1", body["likeCount"])
	}

	code, body = do(t, r, http.MethodDelete, path, "10", nil)
	if code != http.StatusOK || int(body["likeCount"].(float64)) != 0 || body["likedByMe"] != false {
		t.Fatalf("取消评论点赞响应 = %v，期望 likeCount=0 likedByMe=false", body)
	}
}
