package post

// 匿名帖的守护测试。
//
// 核心不变量：**匿名是对外不展示，不是系统不知道**。
// 所以这里要同时验证两件相反的事：
//   - 公共视图里不该出现任何能指认作者的字段；
//   - 管理端仍必须拿得到 authorId（处理举报要用）。
//
// 任何一边破了都是 bug：前者是隐私事故，后者是运营事故。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func anonPost() *Post {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	return &Post{
		ID:          42,
		Board:       BoardCourtyard,
		Title:       "匿名吐槽",
		Body:        "不想被认出来",
		AuthorID:    202502204,
		Anonymous:   true,
		PublishedAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
		Detail:      map[string]any{},
	}
}

// 公共视图必须带 anonymous 标记，且**不含作者 ID**。
func TestAnonymous_PublicViewHidesAuthor(t *testing.T) {
	p := anonPost()
	v := toPublic(p, 0)

	if !v.Anonymous {
		t.Fatal("publicView 应带 anonymous=true，客户端据此显示「匿名用户」")
	}

	// 序列化后不能出现作者 ID。
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "202502204") {
		t.Fatalf("公共视图泄露了作者 ID：%s", s)
	}
	if strings.Contains(s, "authorId") || strings.Contains(s, "authorID") {
		t.Fatalf("公共视图不应有 authorId 字段：%s", s)
	}
}

// 作者本人看自己的匿名帖，isMine 仍为真（要能编辑/删除）。
//
// 这不泄露身份：isMine 只对作者本人为真，别人看到的是 false。
func TestAnonymous_AuthorStillSeesIsMine(t *testing.T) {
	p := anonPost()
	v := toPublic(p, 202502204)
	if !v.IsMine {
		t.Fatal("作者本人看自己的匿名帖，isMine 应为 true（否则无法编辑/删除）")
	}

	// 别人看同一条：isMine 为 false。
	other := toPublic(p, 999999)
	if other.IsMine {
		t.Fatal("其他用户看匿名帖，isMine 不应为 true")
	}
}

// 管理端必须仍拿得到真实作者。
func TestAnonymous_AdminStillSeesAuthor(t *testing.T) {
	p := anonPost()
	v := toAdmin(p)
	if v.AuthorID != p.AuthorID {
		t.Fatalf("管理端应能拿到真实作者 %d，实际 %d", p.AuthorID, v.AuthorID)
	}
	// 同时 publicView 部分仍标记匿名（管理端 UI 要能区分）。
	if !v.Anonymous {
		t.Fatal("管理端视图也应保留 anonymous 标记")
	}
}

// 非匿名帖行为不变（回归保护）。
func TestAnonymous_NormalPostUnchanged(t *testing.T) {
	p := anonPost()
	p.Anonymous = false

	v := toPublic(p, 0)
	if v.Anonymous {
		t.Fatal("非匿名帖不应标记 anonymous")
	}

	// 作者自己看，isMine 仍为真。
	if !toPublic(p, p.AuthorID).IsMine {
		t.Fatal("非匿名帖作者本人 isMine 应为 true")
	}
}
