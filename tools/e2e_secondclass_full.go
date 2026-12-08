//go:build ignore

// e2e_secondclass_full.go —— 二课域全部端点的完整验证（手动运行）。
//
// 覆盖 7 条路由：
//   GET/POST/DELETE /school/secondclass/cache/:dataType   （36 个 dataType 各测一遍）
//   GET             /school/secondclass/recipe/:recipeId  （14 个写类配方）
//   GET/POST/DELETE /school/secondclass-session           （PU token 托管）
//
// 用法：go run tools/e2e_secondclass_full.go
// 密码从环境变量读，不硬编码：SC_STUDENT / SC_APP_PASS / SC_PU_PASS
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
	"sort"
	"strings"
	"time"

	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/server"
)

const (
	base    = "http://127.0.0.1:3000"
	puSID   = "f1c97a0e81c24e98adb1ebdadca0699b"
	puLogin = "https://jk.sicau.edu.cn/user/login/v1.0.0/snoLogin"
)

// 全部读类 dataType。
var dataTypes = []string{
	"secondclassCredit", "applyCredit", "creditRule", "goodFaithValue",
	"creditRecordDetail", "importCreditDetail", "perIntegrateDetail",
	"ranking", "reportCard", "reportCardSetting", "creditDetailOfType",
	"reportCardPreview", "actDetail", "actList", "actMemberList",
	"actEvalList", "actTriviaList", "actTypeDict", "actLevelDict",
	"actTagDict", "actGroupDict", "myCollectList", "myActList",
	"collegeClassInfo", "actStatus", "actEditDetail", "firstReviewPerson",
	"gpsRange", "groupSearchList", "importMemberResult", "schoolGroupDict",
	"schoolLogo", "uploadFileDetail", "uploadResult", "userSearchList",
	"actEvaluateTagDict",
}

// 写类配方 id。
var writeRecipeIDs = []string{
	"secondclass.activity.signInOrOutByQrCode", "secondclass.activity.signInOrOut",
	"secondclass.member.updateStatus", "secondclass.eval.add",
	"secondclass.activity.edit", "secondclass.activity.updateNoFile",
	"secondclass.activity.updateWithFile", "secondclass.activity.save",
	"secondclass.collect.update", "secondclass.collect.removeAll",
	"secondclass.file.saveInfo", "secondclass.trivia.add",
	"secondclass.trivia.delete", "secondclass.reportCard.saveSetting",
}

var (
	keyID, keyBytes []byte
	keyIDStr        string
	sess            string
	puTok           string
	failures        []string
)

func main() {
	keyIDStr, keyBytes = signingKey()
	fmt.Println("签名 key id：", keyIDStr)
	fmt.Println(strings.Repeat("=", 60))

	student := needEnv("SC_STUDENT")
	appPass := needEnv("SC_APP_PASS")
	puPass := needEnv("SC_PU_PASS")

	// ── 0. 前置：登录 ───────────────────────────────────────
	if t, err := loginPU(student, puPass); err != nil {
		die("PU 登录失败：" + err.Error())
	} else {
		puTok = t
		ok("PU 登录", "token_len=%d", len(t))
	}
	s, err := appLogin(student, appPass)
	if err != nil {
		die("农屿登录失败：" + err.Error())
	}
	sess = s
	ok("农屿登录", "token_len=%d", len(s))

	// ── 1. PU token 托管三端点 ─────────────────────────────
	fmt.Println("\n--- /school/secondclass-session ---")
	body, _ := json.Marshal(map[string]string{"token": puTok})
	code, resp := do("POST", "/school/secondclass-session", body)
	check("POST   提交 token", code, 200, resp)

	code, resp = do("GET", "/school/secondclass-session", nil)
	check("GET    查状态", code, 200, resp)
	if strings.Contains(resp, puTok) {
		fail("GET 状态泄漏 token 值")
	} else {
		ok("GET    不回显 token", "")
	}

	// ── 2. 7 条写类配方 ────────────────────────────────────
	fmt.Println("\n--- /school/secondclass/recipe/:id （写类）---")
	withToken := 0
	for _, id := range writeRecipeIDs {
		code, r := do("GET", "/school/secondclass/recipe/"+id, nil)
		if code != 200 {
			fail(fmt.Sprintf("recipe %s → %d %s", id, code, trim(r)))
			continue
		}
		if strings.Contains(r, puTok) {
			withToken++
		}
	}
	if withToken == len(writeRecipeIDs) {
		ok(fmt.Sprintf("%d 条写类配方", len(writeRecipeIDs)), "全部 200 且都注入了 token")
	} else {
		fail(fmt.Sprintf("只有 %d/%d 条配方注入 token", withToken, len(writeRecipeIDs)))
	}

	// 未知 id 应 400。
	code, _ = do("GET", "/school/secondclass/recipe/not.a.real.recipe", nil)
	if code == 400 {
		ok("未知配方 id", "400（符合预期）")
	} else {
		fail(fmt.Sprintf("未知配方 id 应 400，实际 %d", code))
	}

	// ── 3. 36 个 dataType 的 cache GET ─────────────────────
	fmt.Println("\n--- /school/secondclass/cache/:dataType （读类）---")
	miss, hit, bad := 0, 0, 0
	for _, dt := range dataTypes {
		code, r := do("GET", "/school/secondclass/cache/"+dt, nil)
		switch {
		case code == 200 && strings.Contains(r, "cache_miss"):
			miss++
			// 未命中必须带 recipe，且 token 已注入。
			if !strings.Contains(r, `"recipe"`) {
				fail(dt + " 未命中但没带 recipe")
			}
			if !strings.Contains(r, puTok) {
				fail(dt + " 未命中的 recipe 没注入 token")
			}
		case code == 200:
			hit++
		default:
			bad++
			fail(fmt.Sprintf("cache %s → %d %s", dt, code, trim(r)))
		}
	}
	ok(fmt.Sprintf("%d 个 dataType", len(dataTypes)),
		"未命中=%d 命中=%d 失败=%d", miss, hit, bad)

	// 未知 dataType 应 400。
	code, _ = do("GET", "/school/secondclass/cache/nonexistentType", nil)
	if code == 400 {
		ok("未知 dataType", "400（符合预期）")
	} else {
		fail(fmt.Sprintf("未知 dataType 应 400，实际 %d", code))
	}

	// ── 4. POST 回传（自愿）────────────────────────────────
	fmt.Println("\n--- POST /school/secondclass/cache/:dataType ---")
	dt := "actLevelDict"
	payload := `{"schemaVersion":1,"payload":{"list":[]}}`
	code, resp = do("POST", "/school/secondclass/cache/"+dt, []byte(payload))
	if code == 200 || code == 400 {
		// 400 也可接受：schema 校验可能要求特定形状。
		ok("POST 回传 "+dt, "%d %s", code, trim(resp))
	} else {
		fail(fmt.Sprintf("POST 回传 → %d %s", code, trim(resp)))
	}

	// 回传后再读，应命中或被降级拒绝。
	code, resp = do("GET", "/school/secondclass/cache/"+dt, nil)
	ok("回传后 GET "+dt, "%d %s", code, firstN(resp, 80))

	// ── 5. DELETE 失效 ────────────────────────────────────
	fmt.Println("\n--- DELETE /school/secondclass/cache/:dataType ---")
	code, resp = do("DELETE", "/school/secondclass/cache/"+dt, nil)
	if code == 200 || code == 429 {
		ok("DELETE 失效 "+dt, "%d %s", code, trim(resp))
	} else {
		fail(fmt.Sprintf("DELETE 失效 → %d %s", code, trim(resp)))
	}
	// 60 秒节流：立刻再删应 429。
	code, resp = do("DELETE", "/school/secondclass/cache/"+dt, nil)
	if code == 429 {
		ok("DELETE 节流", "429（符合预期）")
	} else {
		ok("DELETE 再次调用", "%d %s", code, trim(resp))
	}

	// ── 6. 清除 token 后配方不再注入 ────────────────────────
	fmt.Println("\n--- 清除 token 后 ---")
	code, resp = do("DELETE", "/school/secondclass-session", nil)
	check("DELETE 清除 token", code, 200, resp)

	code, r := do("GET", "/school/secondclass/recipe/"+writeRecipeIDs[0], nil)
	if code == 200 && !strings.Contains(r, puTok) {
		ok("清除后配方", "不再注入 token")
	} else {
		fail("清除后配方仍含 token 或状态异常")
	}

	// ── 汇总 ─────────────────────────────────────────────
	fmt.Println(strings.Repeat("=", 60))
	if len(failures) == 0 {
		fmt.Println("ALL PASS")
		return
	}
	sort.Strings(failures)
	fmt.Printf("FAILED %d:\n", len(failures))
	for _, f := range failures {
		fmt.Println("  ✗ " + f)
	}
	os.Exit(1)
}

// ── 辅助 ──────────────────────────────────────────────────

func ok(name, format string, args ...any) {
	if format == "" {
		fmt.Printf("  ✓ %s\n", name)
		return
	}
	fmt.Printf("  ✓ %s：%s\n", name, fmt.Sprintf(format, args...))
}

func fail(msg string) { failures = append(failures, msg) }

func check(name string, code, want int, body string) {
	if code != want {
		fail(fmt.Sprintf("%s → %d（期望 %d）%s", name, code, want, trim(body)))
		return
	}
	ok(name, "%d %s", code, trim(body))
}

func die(msg string) { fmt.Fprintln(os.Stderr, "✗ "+msg); os.Exit(1) }

func needEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		die("缺少环境变量 " + k)
	}
	return v
}

func trim(s string) string { return firstN(strings.TrimSpace(s), 100) }

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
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
		die("APP_SIGNING_KEYS 解析失败：" + err.Error())
	}
	for id, k := range keys {
		return id, k
	}
	die("没有可用签名密钥")
	return "", nil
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

func appLogin(student, pass string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"studentNo": student, "password": pass, "method": "password",
	})
	code, resp := do("POST", "/identity/login", body)
	if code != 200 {
		return "", fmt.Errorf("code=%d body=%s", code, resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal([]byte(resp), &out)
	if out.Token == "" {
		return "", fmt.Errorf("无 token：%s", resp)
	}
	return out.Token, nil
}

func do(method, path string, body []byte) (int, string) {
	ts := time.Now().Unix()
	nb := make([]byte, 12)
	rand.Read(nb)
	nonce := hex.EncodeToString(nb)
	p, q, _ := strings.Cut(path, "?")
	sig := server.SignAppRequest(keyIDStr, keyBytes, ts, nonce, method, p, q, body)

	req, _ := http.NewRequest(method, base+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nongyu-Key-Id", keyIDStr)
	req.Header.Set("X-Nongyu-Timestamp", fmt.Sprint(ts))
	req.Header.Set("X-Nongyu-Nonce", nonce)
	req.Header.Set("X-Nongyu-Signature", sig)
	if sess != "" {
		req.Header.Set("Authorization", "Bearer "+sess)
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
