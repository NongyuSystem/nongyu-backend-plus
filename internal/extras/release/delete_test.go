package release_test

// 安装包删除的守护测试。
//
// 重点守三条：
//  1. 先删元数据：删完 latest 不再返回该版本；
//  2. 删掉最新版后 latest 自动回落到次新版（本域「最新=versionCode 最大」的口径）；
//  3. 删除不存在的版本返回 not_found。

import (
	"context"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/extras/release"
	"nongyu-backend-plus/internal/extras/release/store"
	"nongyu-backend-plus/internal/platform"
)

func newReleaseEnv() *release.Service {
	repo := store.NewReleaseMemoryRepo(func() time.Time { return time.Now() })
	return release.New(release.Options{
		Repo:        repo,
		ObjectStore: platform.NewMemoryObjectStore(),
	})
}

func add(t *testing.T, svc *release.Service, code int64) {
	t.Helper()
	_, err := svc.Upload(context.Background(), release.UploadInput{
		AppID: "com.nongyu.app", VersionCode: code, VersionName: "v",
		PackBytes: []byte("apk"), CreatedBy: "admin",
	})
	if err != nil {
		t.Fatalf("上传 %d 失败：%v", code, err)
	}
}

func TestDelete_LatestFallsBack(t *testing.T) {
	svc := newReleaseEnv()
	ctx := context.Background()
	add(t, svc, 100)
	add(t, svc, 200)

	cur, err := svc.Latest(ctx, "com.nongyu.app")
	if err != nil || cur.VersionCode != 200 {
		t.Fatalf("初始最新应为 200，实际 %v err=%v", cur, err)
	}

	if err := svc.Delete(ctx, "com.nongyu.app", 200); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	cur, err = svc.Latest(ctx, "com.nongyu.app")
	if err != nil || cur.VersionCode != 100 {
		t.Fatalf("删掉最新版后应回落到 100，实际 %v err=%v", cur, err)
	}
}

func TestDelete_NotFound(t *testing.T) {
	svc := newReleaseEnv()
	err := svc.Delete(context.Background(), "com.nongyu.app", 999)
	if err == nil {
		t.Fatal("删除不存在的版本应报错")
	}
	code, _ := apperr.CodeOf(err)
	if code != apperr.CodeNotFound {
		t.Fatalf("应为 not_found，实际 %v", code)
	}
}

func TestDelete_ThenGetByRefGone(t *testing.T) {
	svc := newReleaseEnv()
	ctx := context.Background()
	add(t, svc, 100)
	svc.Delete(ctx, "com.nongyu.app", 100)
	if _, err := svc.Get(ctx, "com.nongyu.app", 100); err == nil {
		t.Fatal("删除后按版本取应失败")
	}
}
