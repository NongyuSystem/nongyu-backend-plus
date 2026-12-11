package user_test

// 农屿画像扩展字段的写入语义测试（2026-12-11）。
//
// 重点锁住「不改」与「清空」的区分：
// 这是 PATCH 语义的核心，也是最容易写错的地方——
// 如果用字符串而非指针，两者就分不开，「不传字段」会意外清空用户数据。
//
// 用 service 级测试而不是 HTTP 级：本包既有测试（pii_test / xsgz_test）
// 都是 service 级，且 fakeProfiles 可注入，能直接验证写入结果。

import (
	"context"
	"testing"

	"nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/model"
)

// recordingProfiles 记录最后一次 Upsert 的内容。
type recordingProfiles struct {
	existing model.Profile
	found    bool
	saved    model.Profile
	saveCall int
}

func (r *recordingProfiles) Upsert(_ context.Context, p model.Profile) error {
	r.saved = p
	r.saveCall++
	return nil
}

func (r *recordingProfiles) ByUserID(context.Context, int64) (model.Profile, error) {
	if !r.found {
		return model.Profile{}, platform.ErrNotFound
	}
	return r.existing, nil
}

// newExtrasSvc 造一个可验证写入结果的 Service。
func newExtrasSvc(t *testing.T) (*user.Service, *recordingProfiles) {
	t.Helper()
	repo := &recordingProfiles{found: true, existing: model.Profile{
		UserID:     7,
		Nickname:   "原昵称",
		Badge:      "学霸",
		CoverURL:   "https://cdn.example.com/old.jpg",
		PublicTags: []string{"旧标签"},
	}}
	svc := user.New(&fakeUsers{byID: map[int64]platform.User{
		7: {ID: 7, StudentNo: "202502204", Role: 0, Status: 1},
	}}, repo)
	return svc, repo
}

// nil 指针 = 不改：封面/称号/标签都保持原值。
func TestUpdateExtras_NilKeepsExisting(t *testing.T) {
	svc, repo := newExtrasSvc(t)

	_, err := svc.UpdateExtras(context.Background(), 7, user.Extras{
		Nickname: "原昵称", QQ: "", AvatarURL: "",
		// 三个指针全 nil
	})
	if err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if repo.saved.Badge != "学霸" {
		t.Errorf("未传 badge 应保持原值，实际 %q", repo.saved.Badge)
	}
	if repo.saved.CoverURL != "https://cdn.example.com/old.jpg" {
		t.Errorf("未传 coverUrl 应保持原值，实际 %q", repo.saved.CoverURL)
	}
	if len(repo.saved.PublicTags) != 1 || repo.saved.PublicTags[0] != "旧标签" {
		t.Errorf("未传 publicTags 应保持原值，实际 %v", repo.saved.PublicTags)
	}
}

// 空值 = 主动清空。
func TestUpdateExtras_EmptyClears(t *testing.T) {
	svc, repo := newExtrasSvc(t)

	emptyBadge := ""
	emptyCover := ""
	emptyTags := []string{}
	_, err := svc.UpdateExtras(context.Background(), 7, user.Extras{
		Nickname:   "原昵称",
		Badge:      &emptyBadge,
		CoverURL:   &emptyCover,
		PublicTags: &emptyTags,
	})
	if err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if repo.saved.Badge != "" {
		t.Errorf("显式传空应清空 badge，实际 %q", repo.saved.Badge)
	}
	if repo.saved.CoverURL != "" {
		t.Errorf("显式传空应清空 coverUrl，实际 %q", repo.saved.CoverURL)
	}
	if len(repo.saved.PublicTags) != 0 {
		t.Errorf("显式传空数组应清空标签，实际 %v", repo.saved.PublicTags)
	}
}

// 非 nil 值正常写入。
func TestUpdateExtras_SetsValues(t *testing.T) {
	svc, repo := newExtrasSvc(t)

	badge := "活跃答主"
	cover := "https://cdn.example.com/new.jpg"
	tags := []string{"篮球", "考研"}
	_, err := svc.UpdateExtras(context.Background(), 7, user.Extras{
		Nickname:   "原昵称",
		Badge:      &badge,
		CoverURL:   &cover,
		PublicTags: &tags,
	})
	if err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if repo.saved.Badge != "活跃答主" {
		t.Errorf("badge 应为 活跃答主，实际 %q", repo.saved.Badge)
	}
	if len(repo.saved.PublicTags) != 2 {
		t.Errorf("应有 2 个标签，实际 %v", repo.saved.PublicTags)
	}
}

// 值两端空白应被裁掉。
func TestUpdateExtras_TrimsWhitespace(t *testing.T) {
	svc, repo := newExtrasSvc(t)

	badge := "  学霸  "
	cover := "  https://cdn.example.com/x.jpg  "
	_, err := svc.UpdateExtras(context.Background(), 7, user.Extras{
		Nickname: "原昵称", Badge: &badge, CoverURL: &cover,
	})
	if err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if repo.saved.Badge != "学霸" {
		t.Errorf("badge 应裁掉空白，实际 %q", repo.saved.Badge)
	}
	if repo.saved.CoverURL != "https://cdn.example.com/x.jpg" {
		t.Errorf("coverUrl 应裁掉空白，实际 %q", repo.saved.CoverURL)
	}
}
