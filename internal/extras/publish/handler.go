package publish

// 发布产物的 HTTP 层。
//
//
//	GET /files/publish/{path...}   按相对路径下载 publish/ 下的文件
//
// 需要有效会话（Bearer）。装配层把本组挂在需鉴权的路由组上，本包不重复鉴权。
//
// 为什么用通配路径而不是 ?path= 查询参数：gin 的 `*path` 会保留原样字符串
// （含中文、子目录），而查询参数容易被客户端二次编码，出错时很难判断是
// 客户端编码问题还是服务端解码问题。路径更直观。

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// BasePath 是本包的公开前缀。
const BasePath = "/files/publish"

// Register 挂载下载路由。
func Register(r gin.IRouter, svc *Service) {
	r.GET(BasePath+"/*path", downloadHandler(svc))
}

func downloadHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		// gin 的通配参数带前导斜杠（"/a/b.json"），去掉后交给 NormalizePath。
		raw := c.Param("path")

		f, rc, err := svc.Open(c.Request.Context(), raw)
		if err != nil {
			writePublishErr(c, err)
			return
		}
		defer func() { _ = rc.Close() }()

		// Content-Type 用白名单推断（见 ContentTypeOf），未知一律 octet-stream。
		c.Header("Content-Type", f.ContentType)
		// inline 而不是 attachment：发布产物主要是给 App 直接展示的（如底图），
		// 让浏览器/客户端就地渲染，而不是触发一次下载。
		// 文件名仍给全，客户端要另存时可用。
		c.Header("Content-Disposition", contentDisposition(f.Key))
		c.Header("Content-Length", strconv.FormatInt(f.Size, 10))
		// 发布产物可能被同名覆盖（重新发布），让中间缓存按内容校验而不是按时间。
		c.Header("Cache-Control", "no-cache")
		c.Status(http.StatusOK)
		if _, err := io.Copy(c.Writer, rc); err != nil {
			// 头已发出，无法改成错误响应；只记录（客户端会因长度不符发现截断）。
			_ = c.Error(err)
		}
	}
}

// contentDisposition 生成带 RFC 5987 文件名的头。
//
// 用 inline（而非 attachment）：发布产物主要给 App 直接展示。
// 只用 ASCII 的 filename 会在中文名时变成乱码或丢失扩展名，
// 所以同时给 filename*（UTF-8）与一个保守的 ASCII 兜底名。
func contentDisposition(key string) string {
	base := key
	if i := lastSlash(key); i >= 0 {
		base = key[i+1:]
	}
	if base == "" {
		base = "file"
	}
	// ASCII 兜底：非可打印 ASCII 一律替换成 _。
	safe := make([]rune, 0, len(base))
	for _, r := range base {
		if r >= 0x20 && r < 0x7f && r != '"' && r != '\\' {
			safe = append(safe, r)
		} else {
			safe = append(safe, '_')
		}
	}
	return `inline; filename="` + string(safe) + `"; filename*=UTF-8''` + rfc5987Escape(base)
}

func lastSlash(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

// rfc5987Escape 按 RFC 5987 对参数值做百分号编码（只保留 unreserved 字符）。
func rfc5987Escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b []byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9',
			ch == '-', ch == '.', ch == '_', ch == '~':
			b = append(b, ch)
		default:
			b = append(b, '%', hex[ch>>4], hex[ch&0x0f])
		}
	}
	return string(b)
}

// writePublishErr 把本包哨兵错误映射为客户端可据以行动的响应。
func writePublishErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "发布产物不存在"))
	case errors.Is(err, ErrPathRejected):
		// 路径不合法属于调用方错误，不泄露服务端路径规则细节。
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "路径不合法"))
	case errors.Is(err, ErrTooLarge):
		// 413：内容太大，客户端不该重试。
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"code": "payload_too_large", "message": "文件超过下发上限",
		})
	default:
		apperr.WriteGin(c, err)
	}
}
