//go:build ignore

// e2e_publish.go —— 验证 /files/publish/{path} 的鉴权、下载与穿越防御。
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/server"
)

const backend = "http://127.0.0.1:3000"

var keyIDStr string
var keyBytes []byte

func main() {
	keyIDStr, keyBytes = signingKey()
	student := needEnv("SC_STUDENT")
	pass := needEnv("SC_APP_PASS")

	fail := 0
	check := func(name string, cond bool, detail string) {
		if cond {
			fmt.Printf("  ✓ %-34s %s\n", name, detail)
		} else {
			fmt.Printf("  ✗ %-34s %s\n", name, detail)
			fail++
		}
	}

	fmt.Println("--- 1. 无会话应 401 ---")
	code, body := do("GET", "/files/publish/pubtest.json", "", nil)
	check("无 Bearer", code == 401, fmt.Sprintf("%d %s", code, trim(body)))

	fmt.Println("--- 2. 有会话应 200 且内容正确 ---")
	sess, err := appLogin(student, pass)
	if err != nil {
		fmt.Fprintf(os.Stderr, "登录失败：%v\n", err)
		os.Exit(1)
	}
	code, body = do("GET", "/files/publish/pubtest.json", sess, nil)
	check("下载 pubtest.json", code == 200 && strings.Contains(body, `"hello":"publish"`),
		fmt.Sprintf("%d len=%d", code, len(body)))

	fmt.Println("--- 3. 穿越尝试全部必须被拒 ---")
	for _, p := range []string{
		"/files/publish/../avatars/x.png",
		"/files/publish/a/../../avatars/x.png",
		"/files/publish/..%2Favatars%2Fx.png",
	} {
		code, _ = do("GET", p, sess, nil)
		// 400（拒绝）或 404（落到 publish/ 下不存在）都算安全；绝不能 200。
		check("穿越 "+p, code == 400 || code == 404, fmt.Sprintf("%d", code))
	}

	fmt.Println("--- 4. 不存在应 404 ---")
	code, _ = do("GET", "/files/publish/nope.json", sess, nil)
	check("不存在文件", code == 404, fmt.Sprintf("%d", code))

	fmt.Println("--- 5. 响应头检查 ---")
	code, _, hdr := doWithHeader("GET", "/files/publish/pubtest.json", sess)
	ct := hdr.Get("Content-Type")
	cd := hdr.Get("Content-Disposition")
	cl := hdr.Get("Content-Length")
	check("Content-Type", strings.Contains(ct, "json"), ct)
	check("Content-Disposition", strings.Contains(cd, "filename"), trim(cd))
	check("Content-Length", cl != "" && cl != "0", cl)
	check("Cache-Control", hdr.Get("Cache-Control") == "no-cache", hdr.Get("Cache-Control"))

	fmt.Println(strings.Repeat("=", 60))
	if fail > 0 {
		fmt.Printf("FAILED %d\n", fail)
		os.Exit(1)
	}
	fmt.Println("PUBLISH E2E PASS")
}

func trim(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 90 {
		return s[:90] + "…"
	}
	return s
}

func needEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		fmt.Fprintf(os.Stderr, "缺少环境变量 %s\n", k)
		os.Exit(1)
	}
	return v
}

func signingKey() (string, []byte) {
	raw := strings.TrimSpace(os.Getenv("APP_SIGNING_KEYS"))
	if raw == "" {
		b, _ := os.ReadFile(".env")
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "APP_SIGNING_KEYS=") {
				raw = strings.TrimSpace(strings.TrimPrefix(line, "APP_SIGNING_KEYS="))
				break
			}
		}
	}
	keys, err := config.ParseAppSigningKeys(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "签名密钥解析失败：%v\n", err)
		os.Exit(1)
	}
	for id, k := range keys {
		return id, k
	}
	fmt.Fprintln(os.Stderr, "无可用签名密钥")
	os.Exit(1)
	return "", nil
}

func appLogin(student, pass string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"studentNo": student, "password": pass, "method": "password",
	})
	code, resp := do("POST", "/identity/login", "", body)
	if code != 200 {
		return "", fmt.Errorf("code=%d body=%.200s", code, resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal([]byte(resp), &out)
	return out.Token, nil
}

func do(method, path, bearer string, body []byte) (int, string) {
	code, resp, _ := doWithHeaderBody(method, path, bearer, body)
	return code, resp
}

func doWithHeader(method, path, bearer string) (int, string, http.Header) {
	return doWithHeaderBody(method, path, bearer, nil)
}

func doWithHeaderBody(method, path, bearer string, body []byte) (int, string, http.Header) {
	ts := time.Now().Unix()
	nb := make([]byte, 12)
	rand.Read(nb)
	nonce := hex.EncodeToString(nb)
	p, q, _ := strings.Cut(path, "?")
	sig := server.SignAppRequest(keyIDStr, keyBytes, ts, nonce, method, p, q, body)

	req, _ := http.NewRequest(method, backend+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nongyu-Key-Id", keyIDStr)
	req.Header.Set("X-Nongyu-Timestamp", fmt.Sprint(ts))
	req.Header.Set("X-Nongyu-Nonce", nonce)
	req.Header.Set("X-Nongyu-Signature", sig)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	c := &http.Client{Timeout: 20 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error(), http.Header{}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(raw), resp.Header
}
