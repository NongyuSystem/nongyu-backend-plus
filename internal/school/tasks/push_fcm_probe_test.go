//go:build fcmprobe

// 手动验证脚本（仅 fcmprobe 构建标签下编译，不进正常构建与测试）。
//
// 用途：在真机上验证 FCM 凭据与 OAuth2 链路是否可用。
//
//	go test -tags fcmprobe ./internal/school/tasks/ -run TestFCMProbeLive -v
//
// 只验证「能换到 access token」，不实际投递消息——
// 真投递需要客户端上传的 FCM registration token。
package tasks

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// TestFCMProbeLive 用真实凭据验一次换 token。
//
// 需要环境变量：
//   - FCM_CREDENTIALS_JSON：service account JSON 全文
//   - 或 FCM_CREDENTIALS_FILE：指向该 JSON 的文件路径（本测试自己读）
func TestFCMProbeLive(t *testing.T) {
	cred := os.Getenv("FCM_CREDENTIALS_JSON")
	if cred == "" {
		if path := os.Getenv("FCM_CREDENTIALS_FILE"); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("读凭据文件失败：%v", err)
			}
			cred = string(b)
		}
	}
	if cred == "" {
		t.Skip("未提供 FCM 凭据，跳过")
	}

	doer := platform.NewRealHTTPDoer(platform.RealHTTPDoerOptions{
		// 白名单只放本次需要的两个主机：探针不该有超出需求的出站能力。
		AllowedHosts: []string{"fcm.googleapis.com", "oauth2.googleapis.com"},
		Timeout:      15 * time.Second,
	})
	sender, err := NewFCMSender(cred, "", doer)
	if err != nil {
		t.Fatalf("构造 FCM 发送器失败：%v", err)
	}
	t.Logf("project=%s email=%s", sender.project, sender.email)

	tok, err := sender.accessToken(context.Background())
	if err != nil {
		t.Fatalf("换 access token 失败：%v", err)
	}
	if len(tok) < 20 {
		t.Fatalf("拿到的 token 长度异常：%d", len(tok))
	}
	// 不打印 token 本身（它是活凭据）
	t.Logf("✅ 换到 access token，长度=%d，过期=%s", len(tok), sender.tokenExp.Format("15:04:05"))
}

// TestFCMSendRealProbe 用真实凭据向 FCM 发一条**假 token** 的消息。
//
// 目的：证明「请求真的到达了 FCM 并被它处理」——预期会收到
// 404 UNREGISTERED 或 400 INVALID_ARGUMENT（因为 token 是假的）。
// 拿到这两类响应就说明：JWT 有效、access token 有效、消息结构合法、
// 网络通畅。唯一没验证的是「真设备能收到」，那需要客户端上传的真 token。
func TestFCMSendRealProbe(t *testing.T) {
	cred := os.Getenv("FCM_CREDENTIALS_JSON")
	if cred == "" {
		if path := os.Getenv("FCM_CREDENTIALS_FILE"); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("读凭据文件失败：%v", err)
			}
			cred = string(b)
		}
	}
	if cred == "" {
		t.Skip("未提供 FCM 凭据，跳过")
	}

	doer := platform.NewRealHTTPDoer(platform.RealHTTPDoerOptions{
		AllowedHosts: []string{"fcm.googleapis.com", "oauth2.googleapis.com"},
		Timeout:      20 * time.Second,
	})
	sender, err := NewFCMSender(cred, "", doer)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}

	// 一个格式合法但必然不存在的 token。
	dummy := strings.Repeat("x", 140) + ":APA91b" + strings.Repeat("y", 60)
	err = sender.Send(context.Background(), Device{
		UserID: 0, Platform: PlatformAndroid, Token: dummy,
	}, Notification{Title: "probe", Body: "probe", Data: map[string]string{"k": "v"}})

	if err == nil {
		t.Log("⚠ 假 token 竟然发送成功了（FCM 行为异常，或该 token 真存在）")
		return
	}
	// 这两类错误说明请求已被 FCM 正确受理
	if errors.Is(err, ErrTokenUnregistered) {
		t.Logf("✅ 请求已到达 FCM：token 被判为 UNREGISTERED（预期，因为 token 是假的）")
		return
	}
	msg := err.Error()
	if strings.Contains(msg, "HTTP 400") || strings.Contains(msg, "HTTP 404") {
		t.Logf("✅ 请求已到达 FCM 并被处理：%s（预期，因为 token 是假的）", msg)
		return
	}
	t.Fatalf("❌ 未预期的错误（可能是凭据或网络问题）：%v", err)
}
