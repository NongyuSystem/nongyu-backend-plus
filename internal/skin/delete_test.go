package skin_test

// 皮肤包删除的守护测试。
//
// 重点守两条：
//  1. 不能删当前激活的版本（否则全局单指针悬空，客户端 current 指向不存在的包）；
//  2. 切到别的版本后，原版本可删。
//
// 用内存仓储直接造记录，避开 Upload 对合法 zip 的强校验——这里测的是删除语义，
// 不是 zip 解析。

import (
	"context"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/skin"
	"nongyu-backend-plus/internal/skin/store"
)

func newSkinEnv() (*skin.Service, *store.SkinMemoryRepo) {
	repo := store.NewSkinMemoryRepo(func() time.Time { return time.Now() })
	svc := skin.New(skin.Options{
		Repo:        repo,
		ObjectStore: platform.NewMemoryObjectStore(),
	})
	return svc, repo
}

func TestDelete_CurrentActivatedRejected(t *testing.T) {
	svc, repo := newSkinEnv()
	ctx := context.Background()

	repo.Create(ctx, &skin.Pack{ID: 1, PackID: "default", Version: "1.0.0", ObjectKey: "skins/default/1.0.0/a.zip"})
	if err := svc.Activate(ctx, "default", "1.0.0"); err != nil {
		t.Fatalf("激活失败：%v", err)
	}

	err := svc.Delete(ctx, "default", "1.0.0")
	if err == nil {
		t.Fatal("不能删除当前激活的皮肤包")
	}
	code, _ := apperr.CodeOf(err)
	if code != apperr.CodeConflict {
		t.Fatalf("应为 conflict，实际 %v", code)
	}
}

func TestDelete_AfterSwitchAllowed(t *testing.T) {
	svc, repo := newSkinEnv()
	ctx := context.Background()
	repo.Create(ctx, &skin.Pack{ID: 1, PackID: "default", Version: "1.0.0"})
	repo.Create(ctx, &skin.Pack{ID: 2, PackID: "default", Version: "2.0.0"})
	if err := svc.Activate(ctx, "default", "2.0.0"); err != nil {
		t.Fatal(err)
	}

	if err := svc.Delete(ctx, "default", "1.0.0"); err != nil {
		t.Fatalf("删除非激活版本应成功，实际 %v", err)
	}
}

func TestDelete_RejectsUnsafeSegment(t *testing.T) {
	svc, _ := newSkinEnv()
	if err := svc.Delete(context.Background(), "../evil", "1.0.0"); err == nil {
		t.Fatal("非法 packId 应被拒绝")
	}
}
