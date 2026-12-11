package activity

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

const (
	// MaxDistZipBytes 限制上传的活动前端 dist 压缩包原始体积（30 MiB）。
	MaxDistZipBytes = 30 << 20
	// MaxDistFiles 限制单个 dist 压缩包解压后的最大文件数量。
	MaxDistFiles = 500
	// MaxDistSingleFileBytes 限制单个解压文件的最大体积（10 MiB）。
	MaxDistSingleFileBytes = 10 << 20
	// MaxDistTotalBytes 限制压缩包解压后的总字节数（60 MiB），防止 Zip Bomb。
	MaxDistTotalBytes = 60 << 20
	// MaxCoverBytes 限制活动封面图最大体积（5 MiB）。
	MaxCoverBytes = 5 << 20

	sniffHeaderLen = 512
)

// CoverUploadResult 是封面上传结果。
type CoverUploadResult struct {
	CoverObjectKey string `json:"coverObjectKey"`
	CoverURL       string `json:"coverUrl"`
}

// DistUploadResult 是前端 dist 压缩包解压托管后的结果。
type DistUploadResult struct {
	DistPrefix string `json:"distPrefix"`
	FileCount  int    `json:"fileCount"`
	TotalBytes int64  `json:"totalBytes"`
}

// UploadCover 校验并上传活动封面图到 ObjectStore，随后回写 cover_object_key。
//
// 只认文件头前 512 字节嗅探结果（http.DetectContentType），绝不信任客户端传来的
// 扩展名或 Content-Type，避免伪装脚本或恶意文件被托管。
func (s *Service) UploadCover(ctx context.Context, activityID int64, r io.Reader, size int64, _ string) (CoverUploadResult, error) {
	if s.store == nil {
		return CoverUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "对象存储未配置")
	}
	if _, err := s.repo.FindByID(ctx, activityID); err != nil {
		return CoverUploadResult{}, err
	}
	if size > MaxCoverBytes {
		return CoverUploadResult{}, apperr.Errorf(apperr.CodeAttachmentTooLarge, "封面图片超过 %d 字节上限", MaxCoverBytes)
	}

	// 即使调用方传入的 size <= 0 或虚报较小值，也用 LimitReader(Max+1) 做真实硬限。
	body, err := io.ReadAll(io.LimitReader(r, MaxCoverBytes+1))
	if err != nil {
		return CoverUploadResult{}, fmt.Errorf("activity: 读取封面失败: %w", err)
	}
	if len(body) == 0 {
		return CoverUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "封面图片为空")
	}
	if int64(len(body)) > MaxCoverBytes {
		return CoverUploadResult{}, apperr.Errorf(apperr.CodeAttachmentTooLarge, "封面图片超过 %d 字节上限", MaxCoverBytes)
	}

	head := body
	if len(head) > sniffHeaderLen {
		head = head[:sniffHeaderLen]
	}
	ct := http.DetectContentType(head)
	ext, ok := coverExtByContentType(ct)
	if !ok {
		return CoverUploadResult{}, apperr.Errorf(apperr.CodeUnsupportedMedia, "不支持的封面图片格式：%s", ct)
	}

	hexName, err := random16Hex()
	if err != nil {
		return CoverUploadResult{}, fmt.Errorf("activity: 生成封面文件名失败: %w", err)
	}
	key := fmt.Sprintf("activities/%d/cover/%s.%s", activityID, hexName, ext)

	if _, err := s.store.Put(ctx, key, bytes.NewReader(body), int64(len(body)), ct); err != nil {
		return CoverUploadResult{}, fmt.Errorf("activity: 写入封面对象失败: %w", err)
	}
	if err := s.repo.SetCoverKey(ctx, activityID, key); err != nil {
		return CoverUploadResult{}, err
	}
	return CoverUploadResult{
		CoverObjectKey: key,
		CoverURL:       fmt.Sprintf("/activities/%d/cover", activityID),
	}, nil
}

// UploadDist 解压活动独立前端 dist 压缩包，校验安全限制后写入 ObjectStore，并更新 dist_prefix。
//
// 为什么先完整校验并解压到内存切片再统一写入 ObjectStore：
// 一旦遇到 Zip Bomb、Zip Slip 或缺少 index.html，直接整体拒绝，避免 MinIO 残留半截脏文件。
func (s *Service) UploadDist(ctx context.Context, activityID int64, zipBytes []byte) (DistUploadResult, error) {
	if s.store == nil {
		return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "对象存储未配置")
	}
	if _, err := s.repo.FindByID(ctx, activityID); err != nil {
		return DistUploadResult{}, err
	}
	if len(zipBytes) == 0 {
		return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "压缩包不能为空")
	}
	if int64(len(zipBytes)) > MaxDistZipBytes {
		return DistUploadResult{}, apperr.Errorf(apperr.CodePayloadTooLarge, "压缩包超过 %d 字节上限", MaxDistZipBytes)
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "无效的 zip 压缩包")
	}

	type rawEntry struct {
		relPath string
		zf      *zip.File
	}
	entries := make([]rawEntry, 0, len(zr.File))
	for _, zf := range zr.File {
		name := zf.Name
		// 跳过 macOS 归档元数据目录。
		if name == "__MACOSX" || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		// 即使目录项也要做基础路径穿越检查，防止恶意目录条目混入。
		if zf.FileInfo().IsDir() || strings.HasSuffix(name, "/") {
			trimmed := strings.TrimSuffix(name, "/")
			if trimmed != "" {
				if err := validateZipRelPath(trimmed); err != nil {
					return DistUploadResult{}, err
				}
			}
			continue
		}
		if err := validateZipRelPath(name); err != nil {
			return DistUploadResult{}, err
		}
		entries = append(entries, rawEntry{relPath: name, zf: zf})
		if len(entries) > MaxDistFiles {
			return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "压缩包文件数量超过 %d 上限", MaxDistFiles)
		}
	}
	if len(entries) == 0 {
		return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "压缩包不包含任何有效文件")
	}

	// 若所有文件都位于同一个顶层目录下（例如打包时直接压缩 dist/ 目录），
	// 自动剥离这一层顶层目录，使 index.html 落在根路径。
	if prefix := commonTopDir(entries, func(e rawEntry) string { return e.relPath }); prefix != "" {
		for i := range entries {
			entries[i].relPath = strings.TrimPrefix(entries[i].relPath, prefix)
		}
	}

	hasIndex := false
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if _, dup := seen[e.relPath]; dup {
			return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "压缩包存在重复路径 %q", e.relPath)
		}
		seen[e.relPath] = struct{}{}
		if e.relPath == "index.html" {
			hasIndex = true
		}
	}
	if !hasIndex {
		return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "压缩包缺少根目录 index.html")
	}

	type preparedFile struct {
		relPath     string
		body        []byte
		contentType string
	}
	prepared := make([]preparedFile, 0, len(entries))
	var totalBytes int64
	for _, e := range entries {
		rc, err := e.zf.Open()
		if err != nil {
			return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "读取压缩包文件 %q 失败", e.relPath)
		}
		// 用 LimitReader(MaxDistSingleFileBytes+1) 真实读取，防止压缩头谎报尺寸的 Zip Bomb。
		body, rerr := io.ReadAll(io.LimitReader(rc, MaxDistSingleFileBytes+1))
		_ = rc.Close()
		if rerr != nil {
			return DistUploadResult{}, apperr.Errorf(apperr.CodeValidationFailed, "解压文件 %q 失败", e.relPath)
		}
		if int64(len(body)) > MaxDistSingleFileBytes {
			return DistUploadResult{}, apperr.Errorf(apperr.CodePayloadTooLarge, "文件 %q 超过单文件 %d 字节上限", e.relPath, MaxDistSingleFileBytes)
		}
		totalBytes += int64(len(body))
		if totalBytes > MaxDistTotalBytes {
			return DistUploadResult{}, apperr.Errorf(apperr.CodePayloadTooLarge, "压缩包解压总大小超过 %d 字节上限", MaxDistTotalBytes)
		}
		prepared = append(prepared, preparedFile{
			relPath:     e.relPath,
			body:        body,
			contentType: contentTypeByExt(e.relPath),
		})
	}

	distPrefix := fmt.Sprintf("activities/%d/dist/", activityID)
	for _, f := range prepared {
		key := distPrefix + f.relPath
		if _, err := s.store.Put(ctx, key, bytes.NewReader(f.body), int64(len(f.body)), f.contentType); err != nil {
			return DistUploadResult{}, fmt.Errorf("activity: 写入静态文件 %s 失败: %w", f.relPath, err)
		}
	}

	if err := s.repo.SetDistPrefix(ctx, activityID, distPrefix); err != nil {
		return DistUploadResult{}, err
	}
	return DistUploadResult{
		DistPrefix: distPrefix,
		FileCount:  len(prepared),
		TotalBytes: totalBytes,
	}, nil
}

// OpenDistFile 以流方式打开已发布活动的静态前端文件。
//
// 未发布、已归档、已软删或未上传 dist 的活动统一返回 CodeNotFound，
// 不对外泄露草稿活动是否存在。
func (s *Service) OpenDistFile(ctx context.Context, activityID int64, relPath string) (io.ReadCloser, string, error) {
	if s.store == nil {
		return nil, "", apperr.Errorf(apperr.CodeNotFound, "活动页面不存在")
	}
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return nil, "", err
	}
	if a.Status != StatusPublished || a.DistPrefix == "" {
		return nil, "", apperr.Errorf(apperr.CodeNotFound, "活动页面不存在")
	}

	clean, err := cleanDistRequestPath(relPath)
	if err != nil {
		return nil, "", err
	}

	key := a.DistPrefix + clean
	rc, err := s.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, platform.ErrObjectNotFound) {
			return nil, "", apperr.Errorf(apperr.CodeNotFound, "静态资源不存在")
		}
		return nil, "", fmt.Errorf("activity: 读取静态资源失败: %w", err)
	}
	return rc, contentTypeByExt(clean), nil
}

// OpenCover 以流方式打开活动封面图；活动不存在或未设置封面时返回 CodeNotFound。
func (s *Service) OpenCover(ctx context.Context, activityID int64) (io.ReadCloser, string, error) {
	if s.store == nil {
		return nil, "", apperr.Errorf(apperr.CodeNotFound, "活动封面不存在")
	}
	a, err := s.repo.FindByID(ctx, activityID)
	if err != nil {
		return nil, "", err
	}
	if a.CoverObjectKey == "" {
		return nil, "", apperr.Errorf(apperr.CodeNotFound, "活动封面不存在")
	}
	rc, err := s.store.Get(ctx, a.CoverObjectKey)
	if err != nil {
		if errors.Is(err, platform.ErrObjectNotFound) {
			return nil, "", apperr.Errorf(apperr.CodeNotFound, "活动封面不存在")
		}
		return nil, "", fmt.Errorf("activity: 读取封面失败: %w", err)
	}
	return rc, contentTypeByExt(a.CoverObjectKey), nil
}

// validateZipRelPath 拒绝以 / 开头、含反斜杠、含 NUL、含 .. / . 或空段的路径（Zip Slip 防护）。
func validateZipRelPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\\') || strings.ContainsRune(p, 0) {
		return apperr.Errorf(apperr.CodeValidationFailed, "压缩包包含非法路径 %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return apperr.Errorf(apperr.CodeValidationFailed, "压缩包包含非法路径 %q", p)
		}
	}
	return nil
}

// cleanDistRequestPath 校验并归一化 HTTP 静态资源请求的相对路径。
func cleanDistRequestPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, 0) {
		return "", apperr.Errorf(apperr.CodeValidationFailed, "路径非法")
	}
	// Gin 的通配参数 *filepath 始终带有前导 '/'。
	trimmed := strings.TrimPrefix(raw, "/")
	if trimmed == "" {
		return "index.html", nil
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", apperr.Errorf(apperr.CodeValidationFailed, "路径非法")
		}
	}
	return trimmed, nil
}

// commonTopDir 判断所有文件是否都位于同一个顶层目录下；若是，返回 "<dir>/"，否则返回 ""。
func commonTopDir[T any](items []T, pathOf func(T) string) string {
	if len(items) == 0 {
		return ""
	}
	var top string
	for _, it := range items {
		p := pathOf(it)
		idx := strings.IndexByte(p, '/')
		if idx <= 0 {
			// 存在直接位于根目录的文件，不剥离。
			return ""
		}
		dir := p[:idx+1]
		if top == "" {
			top = dir
		} else if top != dir {
			return ""
		}
	}
	return top
}

func coverExtByContentType(ct string) (string, bool) {
	switch ct {
	case "image/jpeg":
		return "jpg", true
	case "image/png":
		return "png", true
	case "image/gif":
		return "gif", true
	case "image/webp":
		return "webp", true
	default:
		return "", false
	}
}

// contentTypeByExt 按扩展名白名单返回 Content-Type，未知一律降级为 application/octet-stream。
func contentTypeByExt(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".txt":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func random16Hex() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
