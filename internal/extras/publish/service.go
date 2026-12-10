// Package publish 提供「发布产物」的只读下载：客户端按相对路径取 nongyu 桶
// 里 publish/ 前缀下的文件（例如 publish/app-release.json、publish/notice.txt）。
//
// ## 为什么单独一个包而不是塞进 release
//
// release 域管的是**安装包**：它有版本号、应用 id、sha256、latest 指针等业务语义，
// 且是 APK 专用。publish 是**任意发布产物**（JSON 配置、文本、图片都可能），
// 没有版本语义，只需要「按路径取一个对象」。混进去会让 release 的模型变形。
//
// ## 安全边界（改前必读）
//
//  1. **路径前缀强制**：所有 key 一律拼成 `publish/<用户给的路径>`，
//     客户端无法读到桶内 publish/ 之外的对象（桶里还有 avatars 等用户数据）。
//  2. **拒绝穿越**：出现 `..` 段直接拒绝。仅靠前缀拼接挡不住 `publish/../avatars/x`。
//  3. **只读**：本包不提供经由 HTTP 的写入、删除、列表。
//     列举对象会让客户端能枚举整桶。
//  4. 需要有效会话（挂在需鉴权的路由组上，由装配层保证）。
package publish

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"nongyu-backend-plus/internal/platform"
)

// Prefix 是桶内允许访问的固定前缀。
//
// 用常量而不是配置：前缀一旦可配，就能被改成 "" 从而放开整桶——
// 那不是「灵活」，是把安全边界交给运行时配置。
const Prefix = "publish/"

// MaxObjectSize 是允许下发的对象上限（64 MiB）。
//
// publish/ 下放的是配置、文本、小图，不该有超大文件。设上限是为了让
// 「误把大包放进 publish」在下发前就被拦住，而不是把内存/带宽打满。
const MaxObjectSize int64 = 64 << 20

// 本包对外的错误哨兵。handler 据此映射 HTTP 状态码。
var (
	// ErrPathRejected 表示路径不合法（空、含 ..、含反斜杠等）。
	ErrPathRejected = errors.New("publish: 路径不合法")
	// ErrTooLarge 表示对象超过 MaxObjectSize。
	ErrTooLarge = errors.New("publish: 对象超过大小上限")
	// ErrNotFound 表示该对象不存在。
	ErrNotFound = errors.New("publish: 对象不存在")
)

// File 是下发所需的元信息。
type File struct {
	Key         string
	Size        int64
	ContentType string
}

// Service 是发布产物的只读服务。
type Service struct {
	store platform.ObjectStore
	// basePath 是桶内前缀（默认 Prefix）。
	basePath string
}

// Options 构造选项。
type Options struct {
	Store platform.ObjectStore
	// BasePath 覆盖默认前缀；**仅供测试**，生产不要改（见 Prefix 的说明）。
	BasePath string
}

// New 构造服务。store 为 nil 时所有读取都返回「未启用」错误。
func New(opts Options) *Service {
	base := opts.BasePath
	if base == "" {
		base = Prefix
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return &Service{store: opts.Store, basePath: base}
}

// NormalizePath 把客户端给的相对路径规整成桶内的相对 key。
//
// 规则（全部拒绝而不是「尽力修复」：修复会让攻击者有试探空间）：
//   - 去前导 `/`（客户端可能传 /a.json）；
//   - 空路径拒绝；
//   - 含 `..` 段拒绝（不能先 path.Clean 再看——那样 a/../b 会变 b，语义上
//     已经是穿越尝试，只是恰好落在桶内）；
//   - 反斜杠拒绝（Windows 客户端可能带 \，语义不一致）；
//   - 以 / 结尾（目录）拒绝。
func NormalizePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%w: 路径为空", ErrPathRejected)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("%w: 不允许反斜杠", ErrPathRejected)
	}
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return "", fmt.Errorf("%w: 路径为空", ErrPathRejected)
	}
	if strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("%w: 不能是目录", ErrPathRejected)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: 不允许 ..", ErrPathRejected)
		}
		if seg == "" || seg == "." {
			return "", fmt.Errorf("%w: 路径含空段", ErrPathRejected)
		}
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: 路径逃出根目录", ErrPathRejected)
	}
	return clean, nil
}

// Open 校验并打开一个发布产物。调用方必须 Close 返回的 ReadCloser。
func (s *Service) Open(ctx context.Context, rawPath string) (File, io.ReadCloser, error) {
	rel, err := NormalizePath(rawPath)
	if err != nil {
		return File{}, nil, err
	}
	if s.store == nil {
		return File{}, nil, fmt.Errorf("publish: 对象存储未配置")
	}
	key := s.basePath + rel

	// 先 Stat：拿到 Size 才能设 Content-Length（流式响应缺长度会让客户端
	// 无法显示进度，也无法判断是否下载完整），并能在超限时提前拒绝。
	info, err := s.store.Stat(ctx, key)
	if err != nil {
		if errors.Is(err, platform.ErrObjectNotFound) {
			return File{}, nil, ErrNotFound
		}
		return File{}, nil, fmt.Errorf("publish: 读取对象信息失败：%w", err)
	}
	if info.Size > MaxObjectSize {
		return File{}, nil, fmt.Errorf("%w: %d 字节", ErrTooLarge, info.Size)
	}

	rc, err := s.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, platform.ErrObjectNotFound) {
			return File{}, nil, ErrNotFound
		}
		return File{}, nil, fmt.Errorf("publish: 读取对象失败：%w", err)
	}

	ct := info.ContentType
	if ct == "" {
		ct = ContentTypeOf(rel)
	}
	return File{Key: key, Size: info.Size, ContentType: ct}, rc, nil
}

// Put 写入一个发布产物（供运维/测试准备内容；**不暴露为 HTTP 端点**）。
//
// 内容由发布流程/运维放入（mc cp、CI 上传），不该让普通用户能改。
// 保留此方法是为了测试与将来的内部工具。
func (s *Service) Put(ctx context.Context, rawPath string, r io.Reader, size int64, contentType string) error {
	rel, err := NormalizePath(rawPath)
	if err != nil {
		return err
	}
	if s.store == nil {
		return fmt.Errorf("publish: 对象存储未配置")
	}
	if size > MaxObjectSize {
		return fmt.Errorf("%w: %d 字节", ErrTooLarge, size)
	}
	if contentType == "" {
		contentType = ContentTypeOf(rel)
	}
	_, err = s.store.Put(ctx, s.basePath+rel, r, size, contentType)
	return err
}

// ContentTypeOf 按扩展名推断类型（对象存储没存 contentType 时的兜底）。
//
// 未知类型一律 octet-stream，不猜成 text/plain——
// 那会让浏览器把二进制当文本渲染，也可能让某些类型的 XSS 生效。
func ContentTypeOf(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".json":
		return "application/json; charset=utf-8"
	case ".txt", ".md", ".log":
		return "text/plain; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "application/javascript; charset=utf-8"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".zip":
		return "application/zip"
	case ".pdf":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}
