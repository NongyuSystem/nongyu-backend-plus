package tasks

// FCM 发送器（P4）的单元测试。
//
// 用假 HTTPDoer 断言**协议细节**（JWT 结构、请求头、消息体形状），
// 不依赖真实网络与真实凭据——那些由 fcmprobe 手动探针覆盖。

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// stubDoer 记录请求并按 URL 返回预设响应。
type stubDoer struct {
	calls   []*http.Request
	bodies  [][]byte
	respond func(req *http.Request, body []byte) (*http.Response, error)
}

func (s *stubDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	s.calls = append(s.calls, req)
	s.bodies = append(s.bodies, body)
	return s.respond(req, body)
}

func resp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

// genTestSA 生成一个合法的 service account JSON（含真实 RSA 私钥）。
func genTestSA(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成私钥失败：%v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("编码私钥失败：%v", err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	sa := map[string]string{
		"project_id":   "test-project",
		"private_key":  pemStr,
		"client_email": "test@test-project.iam.gserviceaccount.com",
		"token_uri":    fcmTokenURL,
	}
	b, _ := json.Marshal(sa)
	return string(b)
}

// TestNewFCMSenderRejectsEmptyCred 验证空凭据被拒。
func TestNewFCMSenderRejectsEmptyCred(t *testing.T) {
	if _, err := NewFCMSender("  ", "", &stubDoer{}); err == nil {
		t.Fatal("空凭据必须报错")
	}
}

// TestNewFCMSenderRejectsBadJSON 验证非法 JSON 被拒。
func TestNewFCMSenderRejectsBadJSON(t *testing.T) {
	if _, err := NewFCMSender("{not json", "", &stubDoer{}); err == nil {
		t.Fatal("非法 JSON 必须报错")
	}
}

// TestNewFCMSenderRejectsMissingFields 验证缺字段被拒。
func TestNewFCMSenderRejectsMissingFields(t *testing.T) {
	if _, err := NewFCMSender(`{"project_id":"p"}`, "", &stubDoer{}); err == nil {
		t.Fatal("缺 client_email/private_key 必须报错")
	}
}

// TestNewFCMSenderProjectOverride 验证 projectID 覆盖优先级。
func TestNewFCMSenderProjectOverride(t *testing.T) {
	cred := genTestSA(t)
	s, err := NewFCMSender(cred, "override-project", &stubDoer{})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if s.project != "override-project" {
		t.Fatalf("应使用覆盖值，实际 %q", s.project)
	}

	// 不覆盖时用凭据里的
	s2, err := NewFCMSender(cred, "", &stubDoer{})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if s2.project != "test-project" {
		t.Fatalf("应取凭据里的 project_id，实际 %q", s2.project)
	}
}

// TestFCMSignJWTHasThreeParts 验证 JWT 结构。
func TestFCMSignJWTHasThreeParts(t *testing.T) {
	s, err := NewFCMSender(genTestSA(t), "", &stubDoer{})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	jwt, err := s.signJWT()
	if err != nil {
		t.Fatalf("签 JWT 失败：%v", err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT 应为三段，实际 %d", len(parts))
	}

	// 解出 header 与 claims 做断言
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("header 解码失败：%v", err)
	}
	var header map[string]string
	if err := json.Unmarshal(hb, &header); err != nil {
		t.Fatalf("header 解析失败：%v", err)
	}
	if header["alg"] != "RS256" || header["typ"] != "JWT" {
		t.Fatalf("header 不对：%v", header)
	}

	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("claims 解码失败：%v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(cb, &claims); err != nil {
		t.Fatalf("claims 解析失败：%v", err)
	}
	if claims["iss"] != "test@test-project.iam.gserviceaccount.com" {
		t.Fatalf("iss 不对：%v", claims["iss"])
	}
	if claims["scope"] != fcmScope {
		t.Fatalf("scope 不对：%v", claims["scope"])
	}
	if claims["aud"] != fcmTokenURL {
		t.Fatalf("aud 不对：%v", claims["aud"])
	}
}

// TestFCMAccessTokenCaches 验证 access token 被缓存（不重复换）。
func TestFCMAccessTokenCaches(t *testing.T) {
	d := &stubDoer{respond: func(_ *http.Request, _ []byte) (*http.Response, error) {
		return resp(200, `{"access_token":"tok-abc","expires_in":3600,"token_type":"Bearer"}`), nil
	}}
	s, err := NewFCMSender(genTestSA(t), "", d)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}

	for i := 0; i < 3; i++ {
		if _, err := s.accessToken(context.Background()); err != nil {
			t.Fatalf("第 %d 次换 token 失败：%v", i+1, err)
		}
	}
	if len(d.calls) != 1 {
		t.Fatalf("token 应被缓存，实际请求 %d 次", len(d.calls))
	}
}

// TestFCMAccessTokenFailure 验证换 token 失败被正确报错。
func TestFCMAccessTokenFailure(t *testing.T) {
	d := &stubDoer{respond: func(_ *http.Request, _ []byte) (*http.Response, error) {
		return resp(400, `{"error":"invalid_grant"}`), nil
	}}
	s, _ := NewFCMSender(genTestSA(t), "", d)

	if _, err := s.accessToken(context.Background()); err == nil {
		t.Fatal("换 token 失败必须报错")
	}
}

// TestFCMSendBuildsCorrectPayload 验证发送请求的结构。
func TestFCMSendBuildsCorrectPayload(t *testing.T) {
	d := &stubDoer{respond: func(req *http.Request, body []byte) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "oauth2.googleapis.com") {
			return resp(200, `{"access_token":"tok-abc","expires_in":3600}`), nil
		}
		return resp(200, `{"name":"projects/test-project/messages/1"}`), nil
	}}
	s, _ := NewFCMSender(genTestSA(t), "", d)

	err := s.Send(context.Background(), Device{
		UserID: 1, Platform: PlatformAndroid, Token: "device-token-xyz",
	}, Notification{
		Title: "有 2 个新任务", Body: "人工智能导论・实验报告",
		Data: map[string]string{"route": "tasks"}, CollapseKey: "task_board",
	})
	if err != nil {
		t.Fatalf("发送失败：%v", err)
	}

	if len(d.calls) != 2 {
		t.Fatalf("应有 2 次请求（换 token + 发送），实际 %d", len(d.calls))
	}

	sendReq := d.calls[1]
	if !strings.Contains(sendReq.URL.String(), "/v1/projects/test-project/messages:send") {
		t.Fatalf("发送地址不对：%s", sendReq.URL)
	}
	if got := sendReq.Header.Get("Authorization"); got != "Bearer tok-abc" {
		t.Fatalf("Authorization 不对：%q", got)
	}

	var payload struct {
		Message struct {
			Token        string                       `json:"token"`
			Notification struct{ Title, Body string } `json:"notification"`
			Data         map[string]string            `json:"data"`
			Android      struct {
				Priority     string               `json:"priority"`
				Notification struct{ Tag string } `json:"notification"`
			} `json:"android"`
		} `json:"message"`
	}
	if err := json.Unmarshal(d.bodies[1], &payload); err != nil {
		t.Fatalf("消息体解析失败：%v（body=%s）", err, d.bodies[1])
	}
	if payload.Message.Token != "device-token-xyz" {
		t.Fatalf("token 不对：%q", payload.Message.Token)
	}
	if payload.Message.Notification.Title != "有 2 个新任务" {
		t.Fatalf("title 不对：%q", payload.Message.Notification.Title)
	}
	if payload.Message.Data["route"] != "tasks" {
		t.Fatalf("data 不对：%v", payload.Message.Data)
	}
	if payload.Message.Android.Priority != "high" {
		t.Fatalf("priority 应为 high，实际 %q", payload.Message.Android.Priority)
	}
	if payload.Message.Android.Notification.Tag != "task_board" {
		t.Fatalf("tag 应为 collapseKey，实际 %q", payload.Message.Android.Notification.Tag)
	}
}

// TestFCMSendRejectsIOS 验证 iOS 设备被明确拒绝而不是静默成功。
func TestFCMSendRejectsIOS(t *testing.T) {
	s, _ := NewFCMSender(genTestSA(t), "", &stubDoer{})
	err := s.Send(context.Background(), Device{Platform: PlatformIOS, Token: "t"}, Notification{})
	if err == nil {
		t.Fatal("iOS 必须报错（需 APNs）")
	}
	if !strings.Contains(err.Error(), "APNs") {
		t.Fatalf("错误应提示需要 APNs，实际 %v", err)
	}
}

// TestFCMSendDetectsUnregistered 验证 token 失效被识别。
func TestFCMSendDetectsUnregistered(t *testing.T) {
	d := &stubDoer{respond: func(req *http.Request, _ []byte) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "oauth2") {
			return resp(200, `{"access_token":"tok","expires_in":3600}`), nil
		}
		return resp(404, `{"error":{"status":"NOT_FOUND","details":[{"errorCode":"UNREGISTERED"}]}}`), nil
	}}
	s, _ := NewFCMSender(genTestSA(t), "", d)

	err := s.Send(context.Background(), Device{Platform: PlatformAndroid, Token: "dead"}, Notification{})
	if err == nil {
		t.Fatal("应报错")
	}
	if !errors.Is(err, ErrTokenUnregistered) {
		t.Fatalf("应返回 ErrTokenUnregistered，实际 %v", err)
	}
}

// TestFCMSendClearsTokenOn401 验证 401 会清缓存。
func TestFCMSendClearsTokenOn401(t *testing.T) {
	d := &stubDoer{respond: func(req *http.Request, _ []byte) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "oauth2") {
			return resp(200, `{"access_token":"tok","expires_in":3600}`), nil
		}
		return resp(401, `{"error":"unauthorized"}`), nil
	}}
	s, _ := NewFCMSender(genTestSA(t), "", d)

	_ = s.Send(context.Background(), Device{Platform: PlatformAndroid, Token: "t"}, Notification{})
	if s.token != "" {
		t.Fatal("401 后应清空 token 缓存")
	}
}

// TestFCMSendEmptyToken 验证空 token 被拒。
func TestFCMSendEmptyToken(t *testing.T) {
	s, _ := NewFCMSender(genTestSA(t), "", &stubDoer{})
	if err := s.Send(context.Background(), Device{Platform: PlatformAndroid, Token: "  "}, Notification{}); err == nil {
		t.Fatal("空 token 必须报错")
	}
}
