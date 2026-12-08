//go:build ignore

// e2e_score_ranges.go —— 验证新增的 5 个成绩范围端点是否真的下发配方。
//
// 只验证后端侧（不真打教务）：每个 dataType 应返回 200 + cache_miss + recipe，
// 且 recipe.path 与契约文档 docs/tech/契约-教务成绩七范围实测.md §6 一致。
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

// 5 个新增范围 + 期望路径（契约 §6 表格）。
var cases = []struct {
	dt   string
	path string
}{
	{"scoreValidCredit", "/xuesheng/chengji/chengji/sear_ch_xf.asp"},
	{"scoreInnovation", "/xuesheng/chengji/chengji/shsj_cj.asp"},
	{"scorePersonal", "/xuesheng/chengji/chengji/bchengjike.asp"},
	{"rankAll", "/xuesheng/chengji/chengji/zytongall.asp"},
	{"rankFirstRequired", "/xuesheng/chengji/chengji/zytong_cx.asp"},
	// 两个既有范围也顺带核对，确认没被改坏。
	{"score", "/xuesheng/chengji/chengji/sear_ch_all.asp"},
	{"rank", "/xuesheng/chengji/chengji/zytongbf.asp"},
}

var keyIDStr string
var keyBytes []byte

func main() {
	keyIDStr, keyBytes = signingKey()
	student := needEnv("SC_STUDENT")
	pass := needEnv("SC_APP_PASS")

	sess, err := appLogin(student, pass)
	if err != nil {
		die("农屿登录失败：" + err.Error())
	}
	fmt.Printf("登录成功，token_len=%d\n", len(sess))
	fmt.Println(strings.Repeat("=", 70))

	failN := 0
	for _, c := range cases {
		code, raw := do("GET", "/school/jiaowu/cache/"+c.dt, nil, sess)
		if code != 200 {
			fmt.Printf("✗ %-20s HTTP %d  %.120s\n", c.dt, code, raw)
			failN++
			continue
		}
		var resp struct {
			Code    string `json:"code"`
			Address string `json:"address"`
			Method  string `json:"method"`
			Parser  string `json:"parser"`
			Mode    string `json:"mode"`
			Session string `json:"session"`
			Cookies []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"cookies"`
		}
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			fmt.Printf("✗ %-20s JSON 解析失败：%v\n", c.dt, err)
			failN++
			continue
		}
		if os.Getenv("DUMP_RAW") != "" {
			fmt.Printf("--- %s 原始响应 ---\n%s\n", c.dt, raw)
		}
		// 命中缓存也可以（如果之前有客户端回传过），此时没有 address。
		if resp.Code != "cache_miss" {
			fmt.Printf("~ %-20s 已命中缓存，跳过配方核对\n", c.dt)
			continue
		}
		if resp.Address == "" {
			fmt.Printf("✗ %-20s cache_miss 但没有 address\n", c.dt)
			failN++
			continue
		}
		// address 必须包含契约里的相对路径（vpn 形态会加网关前缀）。
		if !strings.Contains(resp.Address, c.path) {
			fmt.Printf("✗ %-20s address 里没有期望路径 %s\n  实际：%s\n", c.dt, c.path, resp.Address)
			failN++
			continue
		}
		fmt.Printf("✓ %-20s parser=%s mode=%s session=%s cookies=%d\n",
			c.dt, resp.Parser, resp.Mode, resp.Session, len(resp.Cookies))
	}

	fmt.Println(strings.Repeat("=", 70))
	if failN > 0 {
		fmt.Printf("FAILED %d / %d\n", failN, len(cases))
		os.Exit(1)
	}
	fmt.Println("SCORE RANGES PASS")
}

func die(msg string) { fmt.Fprintln(os.Stderr, "✗ "+msg); os.Exit(1) }

func needEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		die("缺少环境变量 " + k)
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
		die("签名密钥解析失败：" + err.Error())
	}
	for id, k := range keys {
		return id, k
	}
	die("无可用签名密钥")
	return "", nil
}

func appLogin(student, pass string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"studentNo": student, "password": pass, "method": "password",
	})
	code, resp := do("POST", "/identity/login", body, "")
	if code != 200 {
		return "", fmt.Errorf("code=%d body=%.200s", code, resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal([]byte(resp), &out)
	return out.Token, nil
}

func do(method, path string, body []byte, bearer string) (int, string) {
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
	c := &http.Client{Timeout: 25 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(raw)
}
