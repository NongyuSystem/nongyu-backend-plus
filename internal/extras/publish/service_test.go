package publish_test

// 发布产物下载的守护测试。
//
// 最要紧的是**路径穿越**：本端点让普通用户按路径读对象存储，
// 前缀约束一旦失效，桶里所有用户数据（头像等）都能被读走。
//
// 其余守：404 语义、大小上限、Content-Type 推断、Content-Disposition 编码。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"nongyu-backend-plus/internal/extras/publish"
	"nongyu-backend-plus/internal/platform"
)

// memStore 是最小内存对象存储。
type memStore struct {
	objects map[string][]byte
	types   map[string]string
}

func newMemStore() *memStore {
	return &memStore{objects: map[string][]byte{}, types: map[string]string{}}
}

func (m *memStore) put(key string, data []byte, ct string) {
	m.objects[key] = data
	m.types[key] = ct
}

func (m *memStore) Put(_ context.Context, key string, r io.Reader, size int64, ct string) (platform.ObjectInfo, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return platform.ObjectInfo{}, err
	}
	m.put(key, b, ct)
	return platform.ObjectInfo{Key: key, Size: int64(len(b)), ContentType: ct}, nil
}

func (m *memStore) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := m.objects[key]
	if !ok {
		return nil, platform.ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memStore) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	if _, ok := m.objects[key]; !ok {
		return "", platform.ErrObjectNotFound
	}
	return "https://example.invalid/" + key, nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	if _, ok := m.objects[key]; !ok {
		return platform.ErrObjectNotFound
	}
	delete(m.objects, key)
	return nil
}

func (m *memStore) Stat(_ context.Context, key string) (platform.ObjectInfo, error) {
	b, ok := m.objects[key]
	if !ok {
		return platform.ObjectInfo{}, platform.ErrObjectNotFound
	}
	return platform.ObjectInfo{Key: key, Size: int64(len(b)), ContentType: m.types[key]}, nil
}

// ── 路径规整 ─────────────────────────────────────────────

func TestNormalizePath_RejectsTraversal(t *testing.T) {
	// 这些都必须被拒：任何一条放过，前缀约束就形同虚设。
	bad := []string{
		"../avatars/x.png",
		"a/../../avatars/x.png",
		"publish/../avatars/x.png",
		"..",
		"./../x",
		"/../x",
		"a\\..\\..\\x", // 反斜杠
		"a//b",         // 空段
		"",             // 空
		"   ",          // 空白
		"dir/",         // 目录
	}
	for _, in := range bad {
		if _, err := publish.NormalizePath(in); err == nil {
			t.Errorf("应拒绝 %q，但通过了", in)
		}
	}
}

func TestNormalizePath_AcceptsNormal(t *testing.T) {
	cases := map[string]string{
		"app-release.json":   "app-release.json",
		"/app-release.json":  "app-release.json",
		"sub/dir/notice.txt": "sub/dir/notice.txt",
		"中文文件.json":          "中文文件.json",
		"a/b/../c.json":      "", // 含 .. 段，应拒绝（见下）
	}
	for in, want := range cases {
		got, err := publish.NormalizePath(in)
		if want == "" {
			if err == nil {
				t.Errorf("%q 含 .. 应拒绝，实际得到 %q", in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q 应通过，却报错 %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("%q 规整为 %q，期望 %q", in, got, want)
		}
	}
}

// ── 前缀约束 ─────────────────────────────────────────────

func TestOpen_ForcesPublishPrefix(t *testing.T) {
	store := newMemStore()
	store.put("publish/app.json", []byte(`{"v":1}`), "application/json")
	// 桶里的敏感对象：绝不能读到。
	store.put("avatars/default/1.png", []byte("secret-avatar"), "image/png")

	svc := publish.New(publish.Options{Store: store})

	f, rc, err := svc.Open(context.Background(), "app.json")
	if err != nil {
		t.Fatalf("应能读到 publish/app.json：%v", err)
	}
	defer rc.Close()
	if f.Key != "publish/app.json" {
		t.Fatalf("key 应带 publish/ 前缀，实际 %q", f.Key)
	}
	body, _ := io.ReadAll(rc)
	if string(body) != `{"v":1}` {
		t.Fatalf("内容不符：%q", body)
	}

	// 直接点名 avatars 也必须落在 publish/ 下而读不到。
	if _, _, err := svc.Open(context.Background(), "avatars/default/1.png"); !errors.Is(err, publish.ErrNotFound) {
		t.Fatalf("读 avatars 应 404（因为拼成 publish/avatars/...），实际 %v", err)
	}
	// 穿越尝试必须被拒。
	if _, _, err := svc.Open(context.Background(), "../avatars/default/1.png"); !errors.Is(err, publish.ErrPathRejected) {
		t.Fatalf("穿越应被拒，实际 %v", err)
	}
}

func TestOpen_NotFound(t *testing.T) {
	svc := publish.New(publish.Options{Store: newMemStore()})
	if _, _, err := svc.Open(context.Background(), "nope.json"); !errors.Is(err, publish.ErrNotFound) {
		t.Fatalf("不存在应返回 ErrNotFound，实际 %v", err)
	}
}

func TestOpen_RejectsTooLarge(t *testing.T) {
	store := newMemStore()
	// 造一个超过上限的对象（只用长度信息，不真的分配 64MiB）。
	store.put("publish/big.bin", []byte("x"), "application/octet-stream")
	svc := publish.New(publish.Options{Store: &fakeSizeStore{memStore: store, size: publish.MaxObjectSize + 1}})

	if _, _, err := svc.Open(context.Background(), "big.bin"); !errors.Is(err, publish.ErrTooLarge) {
		t.Fatalf("超限应返回 ErrTooLarge，实际 %v", err)
	}
}

// fakeSizeStore 让 Stat 返回指定大小。
type fakeSizeStore struct {
	*memStore
	size int64
}

func (f *fakeSizeStore) Stat(ctx context.Context, key string) (platform.ObjectInfo, error) {
	info, err := f.memStore.Stat(ctx, key)
	if err != nil {
		return info, err
	}
	info.Size = f.size
	return info, nil
}

// ── Content-Type 推断 ────────────────────────────────────

func TestContentTypeOf(t *testing.T) {
	cases := map[string]string{
		"a.json":        "application/json; charset=utf-8",
		"a.txt":         "text/plain; charset=utf-8",
		"a.png":         "image/png",
		"a.zip":         "application/zip",
		"a.unknown-ext": "application/octet-stream",
		"noext":         "application/octet-stream",
	}
	for in, want := range cases {
		if got := publish.ContentTypeOf(in); got != want {
			t.Errorf("ContentTypeOf(%q)=%q want %q", in, got, want)
		}
	}
}

func TestOpen_ContentTypeFallback(t *testing.T) {
	store := newMemStore()
	// 对象存储没存 contentType，应按扩展名推断。
	store.put("publish/cfg.json", []byte("{}"), "")
	svc := publish.New(publish.Options{Store: store})

	f, rc, err := svc.Open(context.Background(), "cfg.json")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if !strings.HasPrefix(f.ContentType, "application/json") {
		t.Fatalf("应推断为 json，实际 %q", f.ContentType)
	}
}

func TestOpen_NilStoreIsError(t *testing.T) {
	svc := publish.New(publish.Options{})
	if _, _, err := svc.Open(context.Background(), "a.json"); err == nil {
		t.Fatal("未配置存储应报错")
	}
}
