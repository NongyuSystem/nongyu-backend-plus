package platform

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// 校园网分域 DNS 场景：学校域名在校内解析为 10.x / 127.x 私有地址，
// 部署在校园网内的服务端必须能访问显式登记过的主机。
// 断言：登记进 AllowPrivateHosts 的主机可以出站；未登记的同域名仍按 SSRF 拒绝。
func TestRealHTTPDoer_AllowPrivateHostsExemptsOnlyListedHosts(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(target.Listener.Addr().String())

	dnsPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起本地 DNS 响应器失败：%v", err)
	}
	defer dnsPC.Close()
	go serveFakeDNS(dnsPC)

	orig := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(ctx, "udp", dnsPC.LocalAddr().String())
		},
	}
	defer func() { net.DefaultResolver = orig }()

	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	const host = "webvpn.sicau.edu.cn"
	reqURL := "http://" + host + ":" + port + "/"

	// ① 未登记 AllowPrivateHosts：仍被 SSRF 闸门拦下，零出站。
	strict := NewRealHTTPDoer(RealHTTPDoerOptions{AllowedHosts: []string{host}, Timeout: 4 * time.Second})
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	resp, err := strict.Do(context.Background(), req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrUnsafeResolvedIP) || hits.Load() != 0 {
		t.Fatalf("未登记主机应被拒：err=%v hits=%d", err, hits.Load())
	}

	// ② 登记进 AllowPrivateHosts：放行并真的打到靶子。
	allow := NewRealHTTPDoer(RealHTTPDoerOptions{
		AllowedHosts:      []string{host},
		AllowPrivateHosts: []string{host},
		Timeout:           4 * time.Second,
	})
	req2, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	resp2, err := allow.Do(context.Background(), req2)
	if err != nil {
		t.Fatalf("已登记主机应放行：%v", err)
	}
	body, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body) != "ok" || hits.Load() != 1 {
		t.Fatalf("放行后应命中靶子一次：status=%d body=%q hits=%d", resp2.StatusCode, body, hits.Load())
	}

	// ③ AllowPrivateHosts 不能绕过 AllowHosts 白名单。
	other := NewRealHTTPDoer(RealHTTPDoerOptions{
		AllowedHosts:      []string{"eol.sicau.edu.cn"},
		AllowPrivateHosts: []string{host},
		Timeout:           4 * time.Second,
	})
	req3, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	resp3, err := other.Do(context.Background(), req3)
	if resp3 != nil {
		_ = resp3.Body.Close()
	}
	if !errors.Is(err, ErrTargetDenied) {
		t.Fatalf("白名单外主机应 ErrTargetDenied，实际 %v", err)
	}
}
