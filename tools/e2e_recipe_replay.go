//go:build ignore

// e2e_recipe_replay.go —— 用后端下发的配方**真实请求二课平台**，验证配方可用。
//
// 与 e2e_secondclass_full.go 的区别：那个只验证「后端回了 200、配方里有 token」；
// 这个真正拿配方去发请求，确认二课平台认这条配方（也就是客户端照做能否拿到数据）。
//
// 用法（密码走环境变量）：
//
//	SC_STUDENT=... SC_APP_PASS=... SC_PU_PASS=... go run tools/e2e_recipe_replay.go
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/server"
)

const (
	backend = "http://127.0.0.1:3000"
	puBase  = "https://jk.sicau.edu.cn"
	puSID   = "f1c97a0e81c24e98adb1ebdadca0699b"
	puLogin = puBase + "/user/login/v1.0.0/snoLogin"
)

// 选几个有代表性的字典/读类 dataType 回放（都不需要额外业务参数）。
var probeTypes = []string{
	"actLevelDict", "actTypeDict", "actTagDict", "schoolGroupDict",
	"actGroupDict", "actEvaluateTagDict", "creditRule",
}

type recipe struct {
	ID          string `json:"id"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"contentType"`
	Auth        struct {
		In   string `json:"in"`
		Name string `json:"name"`
		From string `json:"from"`
	} `json:"auth"`
	Headers []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
}

func main() {
	keyIDStr, keyBytes = signingKey()
	fmt.Println("签名 key id：", keyIDStr)

	student := needEnv("SC_STUDENT")
	appPass := needEnv("SC_APP_PASS")
	puPass := needEnv("SC_PU_PASS")

	puTok, err := loginPU(student, puPass)
	if err != nil {
		die("PU 登录失败：" + err.Error())
	}
	fmt.Printf("PU 登录成功，token_len=%d\n", len(puTok))

	// 直接把 token 提交给后端，让后端把 token 注入配方（复现客户端真实流程）。
	sess, err := appLogin(student, appPass)
	if err != nil {
		die("农屿登录失败：" + err.Error())
	}
	body, _ := json.Marshal(map[string]string{"token": puTok})
	if code, r := do("POST", "/school/secondclass-session", body, sess); code != 200 {
		die(fmt.Sprintf("提交 token 失败 %d %s", code, r))
	}
	fmt.Println("token 已托管")

	fmt.Println(strings.Repeat("=", 64))
	pass, failN := 0, 0

	for _, dt := range probeTypes {
		// 1. 从后端取「未命中 + 配方」。
		code, raw := do("GET", "/school/secondclass/cache/"+dt, nil, sess)
		if code != 200 {
			fmt.Printf("✗ %-20s 取配方失败 %d\n", dt, code)
			failN++
			continue
		}
		var miss struct {
			Code   string `json:"code"`
			Recipe recipe `json:"recipe"`
		}
		if err := json.Unmarshal([]byte(raw), &miss); err != nil {
			fmt.Printf("✗ %-20s 解析响应失败：%v\n", dt, err)
			failN++
			continue
		}
		if miss.Recipe.Path == "" {
			fmt.Printf("✗ %-20s 配方缺 path\n", dt)
			failN++
			continue
		}

		// 2. 用配方真实请求二课平台。
		status, respBody, err := replay(&miss.Recipe)
		if err != nil {
			fmt.Printf("✗ %-20s 回放请求失败：%v\n", dt, err)
			failN++
			continue
		}

		// 3. 判定：二课平台返回 200 且业务 code 为成功（"0" 或 0）。
		upCode, okCode := parseCode(respBody)
		// token 是否真的出现在配方头里（即后端注入生效）。
		tokenInjected := headerValue(miss.Recipe.Headers, "x-access-token") == puTok

		switch {
		case status != 200:
			fmt.Printf("✗ %-20s 上游 HTTP %d  响应=%.120s\n", dt, status, respBody)
			failN++
		case !okCode:
			fmt.Printf("✗ %-20s 上游 code=%s（非成功）响应=%.120s\n", dt, upCode, respBody)
			failN++
		case !tokenInjected:
			fmt.Printf("✗ %-20s 配方头里没有注入的 token\n", dt)
			failN++
		default:
			fmt.Printf("✓ %-20s 上游 200 code=%s  数据长度=%d\n", dt, upCode, len(respBody))
			pass++
		}
	}

	fmt.Println(strings.Repeat("=", 64))
	fmt.Printf("配方可用性：通过 %d / %d\n", pass, len(probeTypes))
	if failN > 0 {
		os.Exit(1)
	}
	fmt.Println("RECIPE REPLAY PASS")
}

// replay 按配方真实请求二课平台。
//
// 这是对「客户端照配方做」的模拟：方法、路径、Content-Type、全部 headers 都用
// 配方给的；token 来自配方头（后端已注入），客户端不需要自己填。
func replay(r *recipe) (int, string, error) {
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = "GET"
	}
	target := puBase + r.Path

	ct := r.ContentType
	var bodyReader io.Reader
	if method == "POST" {
		// 配方里 contentType=form 的，空表单即可（字段都是 optional 才有这几条）。
		if ct == "form" || ct == "" {
			bodyReader = strings.NewReader(url.Values{}.Encode())
			ct = "application/x-www-form-urlencoded"
		} else {
			bodyReader = bytes.NewReader([]byte("{}"))
		}
	}

	req, err := http.NewRequest(method, target, bodyReader)
	if err != nil {
		return 0, "", err
	}
	if ct != "" && ct != "form" {
		req.Header.Set("Content-Type", ct)
	} else if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, h := range r.Headers {
		if h.Name == "" || h.Value == "" {
			continue
		}
		req.Header.Set(h.Name, h.Value)
	}
	// auth 为 header 时把凭据放进对应头（后端注入的就是这条）。
	if r.Auth.In == "header" && r.Auth.Name != "" {
		if v := headerValue(r.Headers, r.Auth.Name); v != "" {
			req.Header.Set(r.Auth.Name, v)
		}
	}

	c := &http.Client{Timeout: 20 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(raw), nil
}

func headerValue(hs []struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}, name string) string {
	for _, h := range hs {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// parseCode 解析二课响应外壳里的 code（可能是字符串 "0" 或数字 0）。
func parseCode(raw string) (string, bool) {
	var env struct {
		Code json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env.Code) == 0 {
		return "", false
	}
	s := strings.Trim(string(env.Code), `"`)
	return s, s == "0"
}

// 签名密钥（main 里初始化）。
var (
	keyIDStr string
	keyBytes []byte
)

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
		die("APP_SIGNING_KEYS 解析失败：" + err.Error())
	}
	for id, k := range keys {
		return id, k
	}
	die("没有可用签名密钥")
	return "", nil
}

func die(msg string) { fmt.Fprintln(os.Stderr, "✗ "+msg); os.Exit(1) }

func needEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		die("缺少环境变量 " + k)
	}
	return v
}

func loginPU(student, pass string) (string, error) {
	form := strings.NewReader("loginName=" + student + "&password=" + pass + "&sid=" + puSID)
	req, _ := http.NewRequest("POST", puLogin, form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c := &http.Client{Timeout: 20 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Content struct {
			Token string `json:"token"`
		} `json:"content"`
	}
	json.Unmarshal(raw, &out)
	if out.Code != "0" || out.Content.Token == "" {
		return "", fmt.Errorf("code=%s message=%s", out.Code, out.Message)
	}
	return out.Content.Token, nil
}

// appLogin / do 复用与全量脚本相同的签名逻辑。
func appLogin(student, pass string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"studentNo": student, "password": pass, "method": "password",
	})
	code, resp := do("POST", "/identity/login", body, "")
	if code != 200 {
		return "", fmt.Errorf("code=%d body=%s", code, resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal([]byte(resp), &out)
	if out.Token == "" {
		return "", fmt.Errorf("无 token")
	}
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
	c := &http.Client{Timeout: 20 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(raw)
}
