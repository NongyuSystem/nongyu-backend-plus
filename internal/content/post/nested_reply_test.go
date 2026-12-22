package post_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
)

// replyIDOf 从 POST /posts/:id/replies 的响应里取新评论 id。
func replyIDOf(t *testing.T, body map[string]any) int64 {
	t.Helper()
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺 data：%v", body)
	}
	return int64(data["id"].(float64))
}

// addReply 发一条评论；parentID 为 0 表示一级评论。
func addReply(t *testing.T, r *gin.Engine, postID int64, uid string, parentID int64, body string) (int, map[string]any) {
	t.Helper()
	reqBody := map[string]any{"body": body}
	if parentID > 0 {
		reqBody["parentReplyId"] = parentID
	}
	return do(t, r, http.MethodPost, "/posts/"+strconv.FormatInt(postID, 10)+"/replies", uid, reqBody)
}

// TestNestedReply_FlatListKeepsParentChain 多级评论写入后，详情按发布顺序平铺返回，
// 每条都带正确的 parentReplyId——客户端据此画「回复 @N楼」标签。
func TestNestedReply_FlatListKeepsParentChain(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postID := createPost(t, r, "7", "多级评论")
	p := "/posts/" + strconv.FormatInt(postID, 10)

	code, body := addReply(t, r, postID, "8", 0, "一级评论")
	if code != http.StatusCreated {
		t.Fatalf("一级评论失败：%d %v", code, body)
	}
	first := replyIDOf(t, body)

	code, body = addReply(t, r, postID, "9", first, "回复一级评论")
	if code != http.StatusCreated {
		t.Fatalf("二级评论失败：%d %v", code, body)
	}
	second := replyIDOf(t, body)

	code, body = addReply(t, r, postID, "10", second, "回复二级评论")
	if code != http.StatusCreated {
		t.Fatalf("三级评论失败：%d %v", code, body)
	}
	_ = replyIDOf(t, body)

	_, detail := do(t, r, http.MethodGet, p, "7", nil)
	replies, _ := detail["replies"].([]any)
	if len(replies) != 3 {
		t.Fatalf("详情应有 3 条评论，得到 %d", len(replies))
	}
	wantParents := []int64{0, first, second}
	wantBodies := []string{"一级评论", "回复一级评论", "回复二级评论"}
	for i, raw := range replies {
		rv := raw.(map[string]any)
		if rv["body"] != wantBodies[i] {
			t.Fatalf("第 %d 条 body = %v，期望 %q", i, rv["body"], wantBodies[i])
		}
		if got := int64(rv["parentReplyId"].(float64)); got != wantParents[i] {
			t.Fatalf("第 %d 条 parentReplyId = %d，期望 %d", i, got, wantParents[i])
		}
	}
}

// TestNestedReply_RejectsCrossPostParent 父评论必须属于同一帖子，
// 否则 A 帖的评论区能挂 B 帖的评论 id（详情按 post_id 查时永远显示不出来）。
func TestNestedReply_RejectsCrossPostParent(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postA := createPost(t, r, "7", "A")
	postB := createPost(t, r, "7", "B")
	_, body := addReply(t, r, postB, "8", 0, "B 的评论")
	parent := replyIDOf(t, body)

	code, _ := addReply(t, r, postA, "9", parent, "跨帖回复")
	if code != http.StatusNotFound {
		t.Fatalf("跨帖父评论应 404，得到 %d", code)
	}
}

// TestNestedReply_CommentLikeCount 多级评论可被点赞，详情要下发 likeCount 与
// likedByMe（扁平列表里每条评论都要能画点赞按钮）。
func TestNestedReply_CommentLikeCount(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postID := createPost(t, r, "7", "评论点赞")
	_, body := addReply(t, r, postID, "8", 0, "一级评论")
	first := replyIDOf(t, body)
	_, body = addReply(t, r, postID, "9", first, "二级评论")
	second := replyIDOf(t, body)

	p := "/posts/" + strconv.FormatInt(postID, 10)
	likePath := p + "/replies/" + strconv.FormatInt(second, 10) + "/like"
	if code, _ := do(t, r, http.MethodPost, likePath, "10", nil); code != http.StatusOK {
		t.Fatalf("给二级评论点赞失败：%d", code)
	}

	_, detail := do(t, r, http.MethodGet, p, "10", nil)
	replies, _ := detail["replies"].([]any)
	for _, raw := range replies {
		rv := raw.(map[string]any)
		if int64(rv["id"].(float64)) != second {
			continue
		}
		if got := int64(rv["likeCount"].(float64)); got != 1 {
			t.Fatalf("二级评论 likeCount = %d，期望 1", got)
		}
		if rv["likedByMe"] != true {
			t.Fatalf("二级评论 likedByMe = %v，期望 true", rv["likedByMe"])
		}
		return
	}
	t.Fatal("详情里找不到二级评论")
}

// TestNestedReply_IsMine 详情里只有作者本人能看到自己评论的 isMine=true，
// 其他登录用户与匿名读者恒 false（作者身份依旧不下发，匿名口径不变）。
func TestNestedReply_IsMine(t *testing.T) {
	r, _, _, _ := newEnv(t)
	postID := createPost(t, r, "7", "isMine")
	_, body := addReply(t, r, postID, "8", 0, "用户 8 的评论")
	uid8Reply := replyIDOf(t, body)
	_, body = addReply(t, r, postID, "7", 0, "用户 7 的评论")
	uid7Reply := replyIDOf(t, body)
	p := "/posts/" + strconv.FormatInt(postID, 10)

	checks := []struct {
		viewer string
		want   map[int64]bool
	}{
		{"8", map[int64]bool{uid8Reply: true, uid7Reply: false}},
		{"7", map[int64]bool{uid8Reply: false, uid7Reply: true}},
		{"9", map[int64]bool{uid8Reply: false, uid7Reply: false}},
		{"", map[int64]bool{uid8Reply: false, uid7Reply: false}}, // 匿名读者
	}
	for _, c := range checks {
		_, detail := do(t, r, http.MethodGet, p, c.viewer, nil)
		replies, _ := detail["replies"].([]any)
		got := map[int64]bool{}
		for _, raw := range replies {
			rv := raw.(map[string]any)
			got[int64(rv["id"].(float64))] = rv["isMine"] == true
		}
		if len(got) != 2 {
			t.Fatalf("viewer=%s 期望 2 条评论，得到 %d", c.viewer, len(got))
		}
		for id, want := range c.want {
			if got[id] != want {
				t.Fatalf("viewer=%s reply %d 的 isMine = %v，期望 %v", c.viewer, id, got[id], want)
			}
		}
	}
}

// TestNestedReply_TargetUserRecorded 多级评论落库时记录被回复者（父评论作者），
// 一级评论的 target 为 0；这是「谁回复了我」与后续「我的互动」查询的基础。
func TestNestedReply_TargetUserRecorded(t *testing.T) {
	r, _, repo, _ := newEnv(t)
	postID := createPost(t, r, "7", "targetUser")
	_, body := addReply(t, r, postID, "8", 0, "一级评论")
	first := replyIDOf(t, body)
	_, body = addReply(t, r, postID, "9", first, "回复用户 8")
	second := replyIDOf(t, body)

	firstReply, err := repo.FindReplyByID(context.Background(), first)
	if err != nil || firstReply.TargetUserID != 0 {
		t.Fatalf("一级评论 targetUserID = %d（err=%v），期望 0", firstReply.TargetUserID, err)
	}
	secondReply, err := repo.FindReplyByID(context.Background(), second)
	if err != nil || secondReply.TargetUserID != 8 {
		t.Fatalf("二级评论 targetUserID = %d（err=%v），期望 8", secondReply.TargetUserID, err)
	}
}
