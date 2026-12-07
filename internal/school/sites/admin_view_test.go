package sites_test

// 管理端站点的形状测试。
//
// 守两条：
//  1. Site 的 json tag 是小写的（客户端按小写解析，Go 默认导出大写会解不出来）；
//  2. 管理端列表带 steps，客户端才能「读出原值再编辑」。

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

func newAdminServer() *gin.Engine {
	r := gin.New()
	svc := sites.New(sites.Options{Repo: store.NewMemoryRepo()})
	sites.RegisterAdmin(r, svc)
	return r
}

func TestAdminList_LowercaseKeysAndSteps(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newAdminServer()

	// 建一个站点并带两步链路。
	body := `{"name":"教务","url":"https://jiaowu.sicau.edu.cn",
	  "steps":[{"method":"GET","url":"https://jiaowu.sicau.edu.cn/a"},
	           {"method":"POST","url":"https://jiaowu.sicau.edu.cn/b","cookieFrom":"SESSION"}]}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, sites.AdminBasePath, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("创建失败 %d %s", w.Code, w.Body.String())
	}

	// 管理端列表应带小写字名的站点字段与 steps。
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, sites.AdminBasePath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("列表应 200，实际 %d", w.Code)
	}
	text := w.Body.String()
	for _, key := range []string{`"id"`, `"name"`, `"url"`, `"sortOrder"`, `"enabled"`, `"steps"`} {
		if !strings.Contains(text, key) {
			t.Fatalf("响应缺小写字段 %s：%s", key, text)
		}
	}
	// Go 默认导出大写字段名绝不能出现（客户端按小写解析）。
	for _, upper := range []string{`"Name"`, `"URL"`, `"SortOrder"`, `"Enabled"`, `"Steps"`} {
		if strings.Contains(text, upper) {
			t.Fatalf("响应出现大写字段 %s（json tag 没生效）：%s", upper, text)
		}
	}

	var resp struct {
		Items []struct {
			ID    int64  `json:"id"`
			Name  string `json:"name"`
			URL   string `json:"url"`
			Steps []struct {
				Method     string `json:"method"`
				URL        string `json:"url"`
				CookieFrom string `json:"cookieFrom"`
			} `json:"steps"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("非法 JSON：%v", err)
	}
	if len(resp.Items) != 1 || len(resp.Items[0].Steps) != 2 {
		t.Fatalf("应回 1 站 2 步，实际 %+v", resp.Items)
	}
	if resp.Items[0].Steps[1].CookieFrom != "SESSION" {
		t.Fatalf("steps 内容没透传：%+v", resp.Items[0].Steps)
	}
}

func TestCreateResponse_LowercaseKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newAdminServer()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, sites.AdminBasePath,
		bytes.NewBufferString(`{"name":"图书馆","url":"https://lib.sicau.edu.cn"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d", w.Code)
	}
	text := w.Body.String()
	if strings.Contains(text, `"Name"`) || strings.Contains(text, `"URL"`) {
		t.Fatalf("创建响应仍有大写字段：%s", text)
	}
	if !strings.Contains(text, `"name"`) || !strings.Contains(text, `"url"`) {
		t.Fatalf("创建响应缺小写字段：%s", text)
	}
}
