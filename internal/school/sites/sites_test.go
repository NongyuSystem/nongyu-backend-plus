package sites_test

// 校内网站清单域的守护测试。
//
// 重点守四件事：
//  1. GET /school/sites 的形状是客户端写死的 {"data":[...]}，只有 name/url/description；
//  2. needWebVpn 按 X-Nongyu-Campus-Network 动态判，缺失/无法识别回落 vpn；
//  3. cookie 端点只下发步骤，绝不含 cookie 值；
//  4. 写入校验：url 必须 https + *.sicau.edu.cn，挡住开放代理地址源。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school/sites"
	"nongyu-backend-plus/internal/school/sites/store"
)

func init() { gin.SetMode(gin.TestMode) }

func newServer(repo sites.Repo) *gin.Engine {
	r := gin.New()
	svc := sites.New(sites.Options{Repo: repo})
	sites.RegisterSession(r, svc)
	sites.RegisterAdmin(r, svc)
	return r
}

func do(r http.Handler, method, path, body, hdr string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if hdr != "" {
		req.Header.Set(sites.HeaderCampusNetwork, hdr)
	}
	r.ServeHTTP(w, req)
	return w
}

func seed(t *testing.T, r *gin.Engine) {
	t.Helper()
	w := do(r, http.MethodPost, sites.AdminBasePath,
		`{"name":"教务系统","url":"https://jiaowu.sicau.edu.cn","description":"课表成绩",
		  "enabled":true,"steps":[{"title":"登录统一身份认证","url":"https://auth.sicau.edu.cn"}]}`, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("种子写入失败 %d %s", w.Code, w.Body.String())
	}
}

func TestList_EnvelopeDataOnly(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	w := do(r, http.MethodGet, sites.BasePath, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("非法 JSON: %v", err)
	}
	if body.Data == nil {
		t.Fatalf("data 必须是 [] 而不是 null，body=%s", w.Body.String())
	}
}

func TestList_OnlyNameUrlDescription(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	seed(t, r)
	w := do(r, http.MethodGet, sites.BasePath, "", "")
	var body struct {
		Data []map[string]any `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	if len(body.Data) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(body.Data))
	}
	item := body.Data[0]
	for _, forbidden := range []string{"cookieJar", "cookieSteps", "needWebVpn", "cookieGuide"} {
		if _, ok := item[forbidden]; ok {
			t.Fatalf("清单不得含 %s，实际 %s", forbidden, w.Body.String())
		}
	}
	if item["name"] != "教务系统" || item["url"] != "https://jiaowu.sicau.edu.cn" {
		t.Fatalf("name/url 不对：%s", w.Body.String())
	}
}

func TestWebVPN_DynamicByHeader(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	seed(t, r)
	cases := []struct {
		hdr  string
		want bool
	}{
		{"direct", false}, {"campus", false}, {"1", false}, {"true", false},
		{"vpn", true}, {"0", true}, {"", true}, {"garbage", true},
	}
	for _, c := range cases {
		w := do(r, http.MethodGet, sites.BasePath+"/1/webvpn", "", c.hdr)
		if w.Code != http.StatusOK {
			t.Fatalf("webvpn %q 应 200，实际 %d", c.hdr, w.Code)
		}
		var st sites.WebVPNStatus
		json.Unmarshal(w.Body.Bytes(), &st)
		if st.NeedWebVPN != c.want {
			t.Fatalf("hdr=%q needWebVpn=%v want=%v body=%s", c.hdr, st.NeedWebVPN, c.want, w.Body.String())
		}
	}
}

func TestCookies_OnlyStepsNoCookieValue(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	seed(t, r)
	w := do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "登录统一身份认证") {
		t.Fatalf("应下发步骤标题，body=%s", body)
	}
	if strings.Contains(strings.ToLower(body), "cookievalue") || strings.Contains(body, "wengine_vpn_ticket") {
		t.Fatalf("不得下发任何 cookie 值，body=%s", body)
	}
}

func TestCreate_RejectsNonCampusURL(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	w := do(r, http.MethodPost, sites.AdminBasePath,
		`{"name":"外站","url":"https://evil.com","enabled":true}`, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非校内域名应被拒（400），实际 %d body=%s", w.Code, w.Body.String())
	}
	// 写入被拒后清单仍为空。
	list := do(r, http.MethodGet, sites.BasePath, "", "")
	if !strings.Contains(list.Body.String(), `"data":[]`) {
		t.Fatalf("被拒的写入不得落库，body=%s", list.Body.String())
	}
}

func TestCreate_RejectsHTTPAndBadSteps(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	cases := []string{
		`{"name":"x","url":"http://jiaowu.sicau.edu.cn"}`,                         // 非 https
		`{"name":"x","url":"https://jiaowu.sicau.edu.cn","steps":[{"title":""}]}`, // 空标题
		`{"name":"","url":"https://jiaowu.sicau.edu.cn"}`,                         // 空 name
	}
	for _, body := range cases {
		w := do(r, http.MethodPost, sites.AdminBasePath, body, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("应 400，实际 %d body=%s", w.Code, w.Body.String())
		}
	}
}

func TestCreateUpdateDelete(t *testing.T) {
	r := newServer(store.NewMemoryRepo())
	w := do(r, http.MethodPost, sites.AdminBasePath,
		`{"name":"图书馆","url":"https://lib.sicau.edu.cn","enabled":true}`, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("create 应 201，实际 %d %s", w.Code, w.Body.String())
	}
	w = do(r, http.MethodPatch, sites.AdminBasePath+"/1",
		`{"name":"图书馆（新）","url":"https://lib.sicau.edu.cn","enabled":true}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("update 应 200，实际 %d %s", w.Code, w.Body.String())
	}
	list := do(r, http.MethodGet, sites.BasePath, "", "")
	if !strings.Contains(list.Body.String(), "图书馆（新）") {
		t.Fatalf("更新后清单应反映新名字，body=%s", list.Body.String())
	}
	w = do(r, http.MethodDelete, sites.AdminBasePath+"/1", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("delete 应 200，实际 %d", w.Code)
	}
	list = do(r, http.MethodGet, sites.BasePath, "", "")
	if !strings.Contains(list.Body.String(), `"data":[]`) {
		t.Fatalf("删除后清单应为空，body=%s", list.Body.String())
	}
}

func TestAccessModeOf(t *testing.T) {
	cases := map[string]string{
		"direct": "direct", "CAMPUS": "direct", "1": "direct", "true": "direct",
		"vpn": "vpn", "0": "vpn", "false": "vpn", "": "vpn", "??": "vpn",
	}
	for in, want := range cases {
		if got := sites.AccessModeOf(in); got != want {
			t.Fatalf("AccessModeOf(%q)=%q want %q", in, got, want)
		}
	}
}
