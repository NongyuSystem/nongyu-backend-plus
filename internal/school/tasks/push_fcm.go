package tasks

// FCM HTTP v1 发送器（P4）。
//
// 完整链路两步：
//  1. 用 service account JSON 自签 JWT，向 oauth2.googleapis.com 换 access token；
//  2. 用 access token 调 fcm.googleapis.com/v1/projects/{pid}/messages:send。
//
// 两个主机都必须在外站白名单里（assemble_infra.go 的 outboundAllowlist 已含）。
//
// 为什么不用 firebase-admin SDK：它会牵进一大堆依赖（google-cloud libs），
// 而这里只需要「签 JWT + 换个 token + POST 一个 JSON」。手写约 200 行，
// 依赖为零，也不受 SDK 版本升级影响。

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"nongyu-backend-plus/internal/platform"
)

const (
	fcmTokenURL = "https://oauth2.googleapis.com/token"
	fcmSendURL  = "https://fcm.googleapis.com/v1/projects/%s/messages:send"

	// 换 token 的 scope。FCM v1 只需要 messaging。
	fcmScope = "https://www.googleapis.com/auth/firebase.messaging"

	// access token 提前刷新的余量：避免「刚拿到就过期」在发送时踩到。
	tokenRefreshSkew = 2 * time.Minute

	maxFCMBody = 1 << 20
)

// serviceAccount 是 Google service account JSON 的字段子集。
type serviceAccount struct {
	ProjectID   string `json:"project_id"`
	PrivateKey  string `json:"private_key"`
	ClientEmail string `json:"client_email"`
	TokenURI    string `json:"token_uri"`
}

// FCMSender 实现 PushSender，只处理 Android（FCM）。
//
// iOS 走 APNs，是另一套协议；当前版本尚未实现，iOS 设备会被明确跳过
// 而不是静默失败——静默失败会让「iOS 用户收不到推送」变成查不出的问题。
type FCMSender struct {
	doer    platform.HTTPDoer
	project string
	email   string
	key     *rsa.PrivateKey

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// NewFCMSender 从 service account JSON 构造发送器。
//
// credJSON 是 JSON 全文（环境变量注入），不是文件路径。
// doer 必须实现 platform.HTTPDoer——传它而不是直接用 http.Client，
// 是为了让出站白名单、超时、302 策略统一生效。
func NewFCMSender(credJSON, projectIDOverride string, doer platform.HTTPDoer) (*FCMSender, error) {
	if strings.TrimSpace(credJSON) == "" {
		return nil, errors.New("tasks: FCM 凭据为空")
	}
	if doer == nil {
		return nil, errors.New("tasks: FCM 发送器需要 HTTPDoer")
	}

	var sa serviceAccount
	if err := json.Unmarshal([]byte(credJSON), &sa); err != nil {
		return nil, fmt.Errorf("tasks: FCM 凭据不是合法 JSON：%w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, errors.New("tasks: FCM 凭据缺少 client_email 或 private_key")
	}

	project := strings.TrimSpace(projectIDOverride)
	if project == "" {
		project = sa.ProjectID
	}
	if project == "" {
		return nil, errors.New("tasks: 无法确定 FCM project_id（凭据里没有，也没配 FCM_PROJECT_ID）")
	}

	key, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("tasks: FCM 私钥解析失败：%w", err)
	}

	return &FCMSender{
		doer:    doer,
		project: project,
		email:   sa.ClientEmail,
		key:     key,
	}, nil
}

// Project 返回实际生效的 project id（供装配层日志与排障使用）。
func (s *FCMSender) Project() string { return s.project }

// parseRSAPrivateKey 解析 PEM 的 PKCS#8 或 PKCS#1 私钥。
//
// Google 下发的 service account 是 PKCS#8（BEGIN PRIVATE KEY）。
// 同时兼容 PKCS#1 是因为有人会手动转换过格式。
func parseRSAPrivateKey(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("私钥不是合法 PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("私钥不是 RSA")
		}
		return rk, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

// accessToken 返回可用的 access token，必要时刷新。
//
// 缓存到过期前 2 分钟：每条推送都去换一次 token 会白白多一倍请求，
// 而且 Google 对换 token 有频率限制。
func (s *FCMSender) accessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token != "" && time.Now().Before(s.tokenExp.Add(-tokenRefreshSkew)) {
		return s.token, nil
	}

	jwt, err := s.signJWT()
	if err != nil {
		return "", err
	}

	form := "grant_type=" + urlQueryEscape("urn:ietf:params:oauth:grant-type:jwt-bearer") +
		"&assertion=" + urlQueryEscape(jwt)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fcmTokenURL,
		strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.doer.Do(ctx, req)
	if err != nil {
		return "", fmt.Errorf("tasks: 换 FCM token 请求失败：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFCMBody))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		// 错误体里通常有 error/error_description，但**可能含凭据片段**，
		// 只透出状态码与前 200 字节，且由调用方决定是否落日志。
		return "", fmt.Errorf("tasks: 换 FCM token 失败（HTTP %d）", resp.StatusCode)
	}

	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return "", fmt.Errorf("tasks: 换 FCM token 响应解析失败：%w", err)
	}
	if tok.AccessToken == "" {
		return "", errors.New("tasks: 换 FCM token 未返回 access_token")
	}

	s.token = tok.AccessToken
	exp := tok.ExpiresIn
	if exp <= 0 {
		exp = 3600
	}
	s.tokenExp = time.Now().Add(time.Duration(exp) * time.Second)
	return s.token, nil
}

// signJWT 构造 RS256 的 JWT assertion。
func (s *FCMSender) signJWT() (string, error) {
	now := time.Now()
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	claims := map[string]any{
		"iss":   s.email,
		"scope": fcmScope,
		"aud":   fcmTokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}

	hb, _ := json.Marshal(header)
	cb, _ := json.Marshal(claims)

	unsigned := base64.RawURLEncoding.EncodeToString(hb) + "." +
		base64.RawURLEncoding.EncodeToString(cb)

	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("tasks: JWT 签名失败：%w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Send 向单台设备推送。
//
// 只处理 Android：iOS 需要 APNs，未实现时返回明确错误让调用方计入 failed，
// 而不是假装成功。
func (s *FCMSender) Send(ctx context.Context, d Device, n Notification) error {
	if d.Platform != PlatformAndroid {
		return fmt.Errorf("tasks: FCMSender 不支持 platform=%s（iOS 需 APNs）", d.Platform)
	}
	if strings.TrimSpace(d.Token) == "" {
		return errors.New("tasks: 设备 token 为空")
	}

	token, err := s.accessToken(ctx)
	if err != nil {
		return err
	}

	// FCM v1 的消息结构。data 必须是 map[string]string（值为字符串）。
	payload := map[string]any{
		"message": map[string]any{
			"token": d.Token,
			"notification": map[string]any{
				"title": n.Title,
				"body":  n.Body,
			},
			"data": toStringMap(n.Data),
			"android": map[string]any{
				"priority": "high",
				"notification": map[string]any{
					// 用 collapse_key 让同类通知在通知栏合并，不刷屏
					"tag": n.CollapseKey,
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	u := fmt.Sprintf(fcmSendURL, s.project)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := s.doer.Do(ctx, req)
	if err != nil {
		return fmt.Errorf("tasks: FCM 发送失败：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxFCMBody))

	if resp.StatusCode == http.StatusOK {
		return nil
	}

	// 404 + UNREGISTERED 表示 token 已失效 → 调用方应据此禁用该设备。
	if resp.StatusCode == http.StatusNotFound && bytes.Contains(raw, []byte("UNREGISTERED")) {
		return fmt.Errorf("%w: token 已失效", ErrTokenUnregistered)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// access token 失效：清缓存，下次重新换
		s.mu.Lock()
		s.token = ""
		s.mu.Unlock()
		return fmt.Errorf("tasks: FCM 鉴权失败（HTTP 401），已清 token 缓存")
	}
	return fmt.Errorf("tasks: FCM 返回 HTTP %d", resp.StatusCode)
}

// ErrTokenUnregistered 表示 FCM 明确报告该 token 已失效。
//
// 单独定义一个哨兵：调用方据此把设备置 enabled=false，
// 而不是把「设备已卸载 App」当成临时故障反复重试。
var ErrTokenUnregistered = errors.New("tasks: 推送 token 已失效")

// toStringMap 把 map[string]string 复制一份，避免调用方后续改动影响已序列化的内容。
func toStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// urlQueryEscape 是 url.QueryEscape 的本地别名（避免为此引入 net/url 的其它符号）。
func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString("%")
			const hex = "0123456789ABCDEF"
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}
