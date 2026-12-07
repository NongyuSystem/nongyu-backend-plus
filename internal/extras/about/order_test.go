package about_test

// 排序字段的守护测试（真实缺陷回归）。
//
// 缺陷：Honor / Contributor 的 SortOrder 是 `json:"-"`（App 视图不暴露排序权重），
// 而管理端 handler 直接 ShouldBindJSON 到这两个结构体，导致：
//   - 编辑时 JSON 里的 sortOrder 被忽略，恒为 0 → 一改就把排序打回最前；
//   - 创建时同样传不进去。
//
// 修法：管理端用独立的 honorRequest / contributorRequest（含 sortOrder），
// App 侧契约不变。这两条测试直接锁住「传进去的 sortOrder 要生效」。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/extras/about"
	"nongyu-backend-plus/internal/extras/about/store"
)

func newAboutSrv(repo about.Repo) *gin.Engine {
	r := gin.New()
	svc := about.New(about.Options{Repo: repo})
	about.RegisterSession(r, svc, nil)
	about.RegisterAdmin(r, svc)
	return r
}

// postJSON 已在 about_test.go 里定义，这里复用。

func patchJSON(r http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// orderOf 从仓储里读出某条荣誉的排序权重（直接读模型，绕过 JSON）。
func orderOfHonor(t *testing.T, repo *store.AboutMemoryRepo, id int64) int {
	t.Helper()
	list, err := repo.Honors(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range list {
		if h.ID == id {
			return h.SortOrder
		}
	}
	t.Fatalf("找不到荣誉 id=%d", id)
	return 0
}

func TestCreateHonor_KeepsSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	w := postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"一等奖","issuer":"教育厅","sortOrder":42}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("创建应 201，实际 %d %s", w.Code, w.Body.String())
	}
	// 创建响应就要含 sortOrder（管理端要能回显）。
	var resp map[string]any
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["sortOrder"] != float64(42) {
		t.Fatalf("创建响应应回显 sortOrder=42，实际 %v", resp["sortOrder"])
	}
	if got := orderOfHonor(t, repo, 1); got != 42 {
		t.Fatalf("落库的 sortOrder 应为 42，实际 %d（这就是缺陷：恒为 0）", got)
	}
}

func TestUpdateHonor_KeepsSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"旧","issuer":"x","sortOrder":7}`)

	// 编辑时改标题，同时带上原排序 7 —— 不能被重置为 0。
	w := patchJSON(r, about.AdminBasePath+"/honors/1",
		`{"title":"新","issuer":"x","sortOrder":7}`)
	if w.Code != http.StatusOK {
		t.Fatalf("编辑应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if got := orderOfHonor(t, repo, 1); got != 7 {
		t.Fatalf("编辑后 sortOrder 应保持 7，实际 %d（缺陷重现：被重置为 0）", got)
	}
}

func TestUpdateContributor_KeepsSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/contributors",
		`{"name":"张三","group":"IOT工作室","role":"后端","sortOrder":5}`)

	w := patchJSON(r, about.AdminBasePath+"/contributors/1",
		`{"name":"张三","group":"IOT工作室","role":"前端","sortOrder":5}`)
	if w.Code != http.StatusOK {
		t.Fatalf("编辑应 200，实际 %d %s", w.Code, w.Body.String())
	}

	list, err := repo.Contributors(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SortOrder != 5 {
		t.Fatalf("编辑后 sortOrder 应为 5，实际 %+v", list)
	}
}

// App 侧契约不变：/about/honors 不下发 sortOrder（内部排序权重不外泄）。
func TestAppHonors_NoSortOrderLeak(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"一等奖","issuer":"x","sortOrder":99}`)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, about.HonorsPath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("App 侧应 200，实际 %d", w.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("sortOrder")) {
		t.Fatalf("App 侧不应暴露 sortOrder：%s", w.Body.String())
	}
}
