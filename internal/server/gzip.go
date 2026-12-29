package server

import (
	"compress/gzip"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		// BestSpeed 在实时 JSON 接口上压缩率接近 DefaultCompression，但 CPU 开销低得多。
		gw, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		return gw
	},
}

// GzipMiddleware 对客户端支持 gzip 且响应为 JSON/文本类的 HTTP 响应做流式压缩。
//
// 自动跳过：
//   - 客户端未携带 Accept-Encoding: gzip；
//   - WebSocket 升级请求、Range 断点续传请求、HEAD/OPTIONS；
//   - 已有 Content-Encoding 或二进制媒体/安装包/补丁流（仅压缩 JSON/text/js/xml）。
func GzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !acceptsGzip(c.GetHeader("Accept-Encoding")) ||
			isWebSocketUpgrade(c.Request) ||
			c.GetHeader("Range") != "" ||
			c.Request.Method == http.MethodHead ||
			c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}

		orig := c.Writer
		gw := &gzipResponseWriter{ResponseWriter: orig}
		c.Writer = gw
		defer func() {
			gw.finish()
			c.Writer = orig
		}()

		c.Next()
	}
}

func acceptsGzip(header string) bool {
	return strings.Contains(strings.ToLower(header), "gzip")
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func isCompressibleContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if ct == "" {
		return false
	}
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json", "application/javascript", "application/xml":
		return true
	default:
		return strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml")
	}
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	gz      *gzip.Writer
	decided bool
	useGzip bool
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) decide(statusCode int) {
	if w.decided {
		return
	}
	w.decided = true

	if statusCode < http.StatusOK || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		return
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	if !isCompressibleContentType(h.Get("Content-Type")) {
		return
	}

	w.useGzip = true
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length")
	if v := h.Get("Vary"); v == "" {
		h.Set("Vary", "Accept-Encoding")
	} else if !strings.Contains(strings.ToLower(v), "accept-encoding") {
		h.Set("Vary", v+", Accept-Encoding")
	}

	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(w.ResponseWriter)
	w.gz = zw
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	// Gin 的 WriteHeader 只记录状态码，Content-Type 可能在之后由 Render 设置，
	// 因此延迟到 WriteHeaderNow / Write 再决定是否启用 gzip。
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) WriteHeaderNow() {
	w.decide(w.Status())
	w.ResponseWriter.WriteHeaderNow()
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	w.decide(w.Status())
	if w.useGzip && w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *gzipResponseWriter) Flush() {
	if w.useGzip && w.gz != nil {
		_ = w.gz.Flush()
	}
	w.ResponseWriter.Flush()
}

func (w *gzipResponseWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}
