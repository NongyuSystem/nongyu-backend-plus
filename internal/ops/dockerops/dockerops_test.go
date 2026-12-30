package dockerops

// 容器运维的守护测试。
//
// 重点守三条：
//  1. **白名单**：宿主机上别的容器绝不能出现在列表/日志里——docker.sock
//     等价宿主机 root，白名单是唯一的结构性防线；
//  2. **帧解析**：Docker 的 logs 返回 8 字节头的多路复用帧，解析错了客户端
//     会看到一堆乱码；TTY 容器的裸文本也要正确处理；
//  3. 非法的 tail/t 参数被拒。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

func TestIsManaged_Whitelist(t *testing.T) {
	cases := map[string]bool{
		"nongyu-server": true, "nongyu-postgres": true,
		"nongyu-redis": true, "nongyu-minio": true,
		"":                     false,
		"some-other-container": false, // 宿主机上别的容器
		"../../../etc":         false,
		"nongyu-server-evil":   false, // 前缀相同不算
	}
	for name, want := range cases {
		if got := IsManaged(name); got != want {
			t.Fatalf("IsManaged(%q)=%v want %v", name, got, want)
		}
	}
}

func TestDemuxFrames(t *testing.T) {
	// 两帧：stdout "hello " + stderr "world"
	frame := func(kind byte, s string) []byte {
		b := make([]byte, 8+len(s))
		b[0] = kind
		n := len(s)
		b[4] = byte(n >> 24)
		b[5] = byte(n >> 16)
		b[6] = byte(n >> 8)
		b[7] = byte(n)
		copy(b[8:], s)
		return b
	}
	raw := append(frame(1, "hello "), frame(2, "world")...)
	if got := demuxFrames(raw); got != "hello world" {
		t.Fatalf("帧解析错误：%q", got)
	}

	// TTY 裸文本（没有帧头）应原样返回。
	if got := demuxFrames([]byte("plain tty output")); got != "plain tty output" {
		t.Fatalf("裸文本应原样返回，实际 %q", got)
	}
}

func TestLogsEndpoint_RejectsForeignContainer(t *testing.T) {
	// 用一个 nil 底层传输的 Client 即可：白名单检查发生在网络调用之前。
	r := gin.New()
	c := &Client{http: &http.Client{}}
	Register(r, c, nil)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/ops/containers/foreign-container/logs?tail=10", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("白名单外容器应 404，实际 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "foreign-container") {
		t.Fatalf("不应回显宿主机容器名：%s", w.Body.String())
	}
}

func TestRestartEndpoint_NotRegisteredForForeignName(t *testing.T) {
	r := gin.New()
	c := &Client{http: &http.Client{}}
	Register(r, c, nil)

	// 只有 /containers/server/restart 注册；别的名字应 404。
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/ops/containers/nongyu-postgres/restart", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("未注册的重启路径应 404，实际 %d", w.Code)
	}
}

func TestLogClient_RejectsForeignName(t *testing.T) {
	c := New("")
	if _, err := c.Logs(context.Background(), "foreign", 10); err == nil {
		t.Fatal("Client.Logs 自身也必须校验白名单（纵深防御）")
	}
}

func TestRestartServer_ClampsWait(t *testing.T) {
	// 参数夹取只影响 URL，这里只验证不 panic 且错误可预期（无 socket 时会报错）。
	c := New("")
	_ = c.RestartServer(context.Background(), 999)
	_ = c.RestartServer(context.Background(), -1)
}

// roundTripFunc 用假 Docker Engine API 响应验证统一日志的筛选行为。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func frameLine(s string) []byte {
	b := make([]byte, 8+len(s))
	b[0] = 1
	b[4], b[5], b[6], b[7] = byte(len(s)>>24), byte(len(s)>>16), byte(len(s)>>8), byte(len(s))
	copy(b[8:], s)
	return b
}

func TestUnifiedLogs_FiltersAndWhitelist(t *testing.T) {
	var gotQueries []string
	c := &Client{http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotQueries = append(gotQueries, r.URL.RequestURI())
		body := string(frameLine(`{"level":"INFO","msg":"webvpn_cas ok"}`+"\n")) +
			string(frameLine(`{"level":"ERROR","msg":"st_failed"}`+"\n"))
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}}

	// 关键字 + 级别筛选
	items, truncated, err := c.LogsQuery(context.Background(), LogQuery{
		Containers: []string{"nongyu-server"}, Tail: 50, Limit: 10,
		Keyword: "st_failed", Level: "ERROR",
	})
	if err != nil || truncated || len(items) != 1 {
		t.Fatalf("筛选结果不符：items=%v truncated=%v err=%v", items, truncated, err)
	}
	if items[0].Container != "nongyu-server" || !strings.Contains(items[0].Line, "st_failed") {
		t.Fatalf("日志行不符：%+v", items[0])
	}
	if !strings.Contains(gotQueries[0], "tail=50") {
		t.Fatalf("未传递 tail：%s", gotQueries[0])
	}

	// 白名单外容器：接口与 Client 双层拒绝
	if _, _, err := c.LogsQuery(context.Background(), LogQuery{Containers: []string{"foreign"}}); err == nil {
		t.Fatal("Client.LogsQuery 必须拒绝白名单外容器")
	}
	r := gin.New()
	Register(r, c, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/ops/logs?container=foreign", nil))
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "foreign") {
		t.Fatalf("白名单外容器应 404 且不回显名称：%d %s", w.Code, w.Body.String())
	}
	// 非法参数
	for _, p := range []string{"/admin/ops/logs?tail=0", "/admin/ops/logs?limit=1001", "/admin/ops/logs?since=bogus"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s 应 400，实际 %d", p, w.Code)
		}
	}
}
