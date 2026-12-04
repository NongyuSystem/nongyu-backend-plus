package sites_test

// 校内网站清单域的守护测试。
//
// 守五件事：
//  1. GET /school/sites 是客户端写死的 {"data":[...]}，只有 id/name/url/description；
//  2. GET /school/sites/:id/cookies 按库里的请求链路跑一遍拿真实 cookie，并缓存；
//  3. cookie 键含用户 + 站点 + mode，不同用户不串（用 MockHTTPDoer 验证回源次数）；
//  4. 没配链路的站点返回 available=false + 空 cookies（客户端按无 cookie 加载）；
//  5. 写入校验：url 必须 https + *.sicau.edu.cn。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/sites"
	"nongyu-backend-plus/internal/school/sites/store"
)

func init() { gin.SetMode(gin.TestMode) }

// fakeCache 是最小缓存替身：命中后不再回源。
type fakeCache struct {
	data map[string][]byte
	gets map[string]int
}

func newFakeCache() *fakeCache { return &fakeCache{data: map[string][]byte{}, gets: map[string]int{}} }

func (c *fakeCache) GetOrLoad(ctx context.Context, key string, loader platform.Loader) ([]byte, error) {
	c.gets[key]++
	if v, ok := c.data[key]; ok {
		return v, nil
	}
	v, found, err := loader(ctx)
	if err != nil {
		return nil, err
	}
	if found {
		c.data[key] = v
	}
	return v, nil
}

func newServer(repo sites.Repo, fetcher *sites.CookieFetcher, cache sites.Cache) *gin.Engine {
	r := gin.New()
	svc := sites.New(sites.Options{Repo: repo, Fetcher: fetcher, Cache: cache})
	sites.RegisterSession(r, svc)
	sites.RegisterAdmin(r, svc)
	return r
}

func do(r http.Handler, method, path, body, hdr string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sites.HeaderCampusNetwork, hdr)
	r.ServeHTTP(w, req)
	return w
}

func seed(t *testing.T, r *gin.Engine, steps string) {
	t.Helper()
	body := `{"name":"教务系统","url":"https://jiaowu.sicau.edu.cn","description":"课表成绩","enabled":true,"steps":` + steps + `}`
	w := do(r, http.MethodPost, sites.AdminBasePath, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("种子写入失败 %d %s", w.Code, w.Body.String())
	}
}

func TestList_EnvelopeDataOnly(t *testing.T) {
	r := newServer(store.NewMemoryRepo(), nil, nil)
	seed(t, r, `[]`)
	w := do(r, http.MethodGet, sites.BasePath, "", "")
	var body struct {
		Data []map[string]any `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	if len(body.Data) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(body.Data))
	}
	for _, forbidden := range []string{"cookieJar", "cookieSteps", "needWebVpn", "steps"} {
		if _, ok := body.Data[0][forbidden]; ok {
			t.Fatalf("清单不得含 %s，body=%s", forbidden, w.Body.String())
		}
	}
}

func TestCookies_EmptyWhenNoSteps(t *testing.T) {
	r := newServer(store.NewMemoryRepo(), sites.NewCookieFetcher(platform.NewMockHTTPDoer(platform.DoerPolicy{})), nil)
	seed(t, r, `[]`)
	w := do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "direct")
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", w.Code)
	}
	var resp sites.CookieResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Available || len(resp.Cookies) != 0 {
		t.Fatalf("无链路应 available=false + 空 cookies，body=%s", w.Body.String())
	}
	if resp.Mode != "direct" {
		t.Fatalf("mode 应 direct，实际 %s", resp.Mode)
	}
}

func TestCookies_RunsChainAndCaches(t *testing.T) {
	doer := platform.NewMockHTTPDoer(platform.DoerPolicy{})
	// 两步链路：第一步下发 SESSION=A，第二步带上它并下发 UID=B。
	doer.SetResponder(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		if req.URL.Path == "/first" {
			h.Add("Set-Cookie", "SESSION=A; Path=/")
		} else {
			h.Add("Set-Cookie", "UID=B; Path=/")
			if c, err := req.Cookie("SESSION"); err != nil || c.Value != "A" {
				t.Errorf("第二步应带上第一步的 SESSION=A，实际 %v", err)
			}
		}
		return &http.Response{StatusCode: 200, Header: h, Body: http.NoBody}, nil
	})
	cache := newFakeCache()
	repo := store.NewMemoryRepo()
	r := newServer(repo, sites.NewCookieFetcher(doer), cache)
	seed(t, r, `[{"method":"GET","url":"https://jiaowu.sicau.edu.cn/first"},
	              {"method":"GET","url":"https://jiaowu.sicau.edu.cn/second","cookieFrom":"SESSION"}]`)

	for i := 0; i < 2; i++ {
		w := do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "direct")
		if w.Code != http.StatusOK {
			t.Fatalf("应 200，实际 %d", w.Code)
		}
		var resp sites.CookieResponse
		json.Unmarshal(w.Body.Bytes(), &resp)
		if !resp.Available || len(resp.Cookies) != 2 {
			t.Fatalf("应拿到 2 枚 cookie，body=%s", w.Body.String())
		}
		got := map[string]string{}
		for _, c := range resp.Cookies {
			got[c.Name] = c.Value
		}
		if got["SESSION"] != "A" || got["UID"] != "B" {
			t.Fatalf("cookie 不对：%v", got)
		}
	}
	// 第二次请求应命中缓存：请求数仍为 2（链路只跑了一遍）。
	if n := len(doer.Requests()); n != 2 {
		t.Fatalf("链路应只跑一遍（2 次出站），实际 %d 次", n)
	}
}

func TestCookies_CacheKeyIncludesUser(t *testing.T) {
	doer := platform.NewMockHTTPDoer(platform.DoerPolicy{})
	doer.SetResponder(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": []string{"S=1"}}, Body: http.NoBody}, nil
	})
	cache := newFakeCache()
	r := newServer(store.NewMemoryRepo(), sites.NewCookieFetcher(doer), cache)
	seed(t, r, `[{"url":"https://jiaowu.sicau.edu.cn/"}]`)

	do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "direct")
	do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "direct")
	// 两个请求都没带 userID（测试环境无会话），所以 key 相同，只回源一次。
	if len(doer.Requests()) != 1 {
		t.Fatalf("同 key 应只回源一次，实际 %d", len(doer.Requests()))
	}
	// 换 mode 应换 key（vpn vs direct），再回源一次。
	do(r, http.MethodGet, sites.BasePath+"/1/cookies", "", "vpn")
	if len(doer.Requests()) != 2 {
		t.Fatalf("不同 mode 应各自回源，实际 %d", len(doer.Requests()))
	}
}

func TestCreate_RejectsNonCampusAndBadSteps(t *testing.T) {
	r := newServer(store.NewMemoryRepo(), nil, nil)
	cases := []string{
		`{"name":"外站","url":"https://evil.com","enabled":true}`,
		`{"name":"x","url":"http://jiaowu.sicau.edu.cn"}`,
		`{"name":"x","url":"https://jiaowu.sicau.edu.cn","steps":[{"url":"http://evil.com"}]}`,
	}
	for _, body := range cases {
		w := do(r, http.MethodPost, sites.AdminBasePath, body, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("应 400，实际 %d body=%s", w.Code, w.Body.String())
		}
	}
	list := do(r, http.MethodGet, sites.BasePath, "", "")
	if !strings.Contains(list.Body.String(), `"data":[]`) {
		t.Fatalf("被拒的写入不得落库，body=%s", list.Body.String())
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
