package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGzipMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := New()
	bigPayload := strings.Repeat(`{"id":1,"title":"农屿校园课程与活动信息流","board":"second_class"},`, 40)
	jsonBody := "[" + strings.TrimSuffix(bigPayload, ",") + "]"

	r.GET("/api/list", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(jsonBody))
	})
	r.GET("/api/apk", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/vnd.android.package-archive", []byte(jsonBody))
	})
	r.GET("/api/empty", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	// 1. 支持 gzip 的 JSON 响应：应压缩并显著缩小体积，解压后逐字节一致。
	req := httptest.NewRequest(http.MethodGet, "/api/list", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	if got := w.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding 应为 gzip，实际 %q", got)
	}
	if !strings.Contains(strings.ToLower(w.Header().Get("Vary")), "accept-encoding") {
		t.Fatalf("Vary 应包含 Accept-Encoding，实际 %q", w.Header().Get("Vary"))
	}
	if w.Body.Len() >= len(jsonBody)/2 {
		t.Fatalf("gzip 压缩率不及预期：compressed=%d raw=%d", w.Body.Len(), len(jsonBody))
	}
	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("解压失败：%v", err)
	}
	decompressed, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || string(decompressed) != jsonBody {
		t.Fatalf("解压内容不一致：err=%v len=%d", err, len(decompressed))
	}

	// 2. 不带 Accept-Encoding: gzip：不压缩。
	reqPlain := httptest.NewRequest(http.MethodGet, "/api/list", nil)
	wPlain := httptest.NewRecorder()
	r.ServeHTTP(wPlain, reqPlain)
	if wPlain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("未请求 gzip 时不应压缩")
	}
	if wPlain.Body.String() != jsonBody {
		t.Fatalf("未压缩响应体不一致")
	}

	// 3. 二进制 APK 响应：不压缩。
	reqAPK := httptest.NewRequest(http.MethodGet, "/api/apk", nil)
	reqAPK.Header.Set("Accept-Encoding", "gzip")
	wAPK := httptest.NewRecorder()
	r.ServeHTTP(wAPK, reqAPK)
	if wAPK.Header().Get("Content-Encoding") != "" {
		t.Fatalf("APK 二进制响应不应压缩")
	}

	// 4. Range 请求：不压缩。
	reqRange := httptest.NewRequest(http.MethodGet, "/api/list", nil)
	reqRange.Header.Set("Accept-Encoding", "gzip")
	reqRange.Header.Set("Range", "bytes=0-10")
	wRange := httptest.NewRecorder()
	r.ServeHTTP(wRange, reqRange)
	if wRange.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Range 请求不应压缩")
	}

	// 5. WebSocket 升级请求：跳过。
	reqWS := httptest.NewRequest(http.MethodGet, "/api/list", nil)
	reqWS.Header.Set("Accept-Encoding", "gzip")
	reqWS.Header.Set("Upgrade", "websocket")
	wWS := httptest.NewRecorder()
	r.ServeHTTP(wWS, reqWS)
	if wWS.Header().Get("Content-Encoding") != "" {
		t.Fatalf("WebSocket 升级请求不应压缩")
	}

	// 6. 204 No Content：不压缩。
	req204 := httptest.NewRequest(http.MethodGet, "/api/empty", nil)
	req204.Header.Set("Accept-Encoding", "gzip")
	w204 := httptest.NewRecorder()
	r.ServeHTTP(w204, req204)
	if w204.Header().Get("Content-Encoding") != "" {
		t.Fatalf("204 不应压缩")
	}
}
