package about_test

// 排序读取与「不传即保留」的守护测试（缺陷链的后半段）。
//
// 前一轮修好了写入（自定义请求体），但读取仍缺：
//   - 管理端没有 GET /admin/about/honors|contributors；
//   - App 侧两端点的 SortOrder 是 json:"-" → 客户端读不到现有排序；
//   - 于是编辑时只能传 0，等于被迫清空。
//
// 本轮补：管理端 GET（含 sortOrder）+ PATCH 的 SortOrder 改 *int（不传保留原值）。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/extras/about"
	"nongyu-backend-plus/internal/extras/about/store"
)

func TestAdminListHonors_ExposesSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"一等奖","issuer":"教育厅","sortOrder":42}`)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, about.AdminBasePath+"/honors", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("管理端列表应 200，实际 %d", w.Code)
	}
	var resp struct {
		Items []struct {
			Title     string `json:"title"`
			SortOrder int    `json:"sortOrder"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("非法 JSON：%v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].SortOrder != 42 {
		t.Fatalf("管理端列表应返回 sortOrder=42，实际 %+v", resp.Items)
	}
}

func TestAdminListContributors_ExposesSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/contributors",
		`{"name":"张三","group":"IOT工作室","role":"后端","sortOrder":9}`)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, about.AdminBasePath+"/contributors", nil))
	var resp struct {
		Items []struct {
			Name      string `json:"name"`
			SortOrder int    `json:"sortOrder"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("非法 JSON：%v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].SortOrder != 9 {
		t.Fatalf("管理端列表应返回 sortOrder=9，实际 %+v", resp.Items)
	}
}

// PATCH **不传** sortOrder 时必须保留原值，而不是清成 0。
// 这是「客户端读不到排序 → 只能不传 → 不该丢」这条链的关键。
func TestUpdateHonor_OmittedSortOrderKeepsValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"旧","issuer":"x","sortOrder":7}`)

	// 只改标题，完全不传 sortOrder。
	w := patchJSON(r, about.AdminBasePath+"/honors/1", `{"title":"新","issuer":"x"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("编辑应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if got := orderOfHonor(t, repo, 1); got != 7 {
		t.Fatalf("未传 sortOrder 时应保留 7，实际 %d（客户端不传就被清空）", got)
	}
}

func TestUpdateContributor_OmittedSortOrderKeepsValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/contributors",
		`{"name":"张三","group":"IOT工作室","role":"后端","sortOrder":5}`)

	w := patchJSON(r, about.AdminBasePath+"/contributors/1",
		`{"name":"张三","group":"IOT工作室","role":"前端"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("编辑应 200，实际 %d %s", w.Code, w.Body.String())
	}
	list, err := repo.Contributors(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SortOrder != 5 {
		t.Fatalf("未传 sortOrder 时应保留 5，实际 %+v", list)
	}
}

// 显式传 0 仍应生效（区分「不传」与「传 0」）。
func TestUpdateHonor_ExplicitZeroStillApplies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"旧","issuer":"x","sortOrder":7}`)
	patchJSON(r, about.AdminBasePath+"/honors/1", `{"title":"新","issuer":"x","sortOrder":0}`)

	if got := orderOfHonor(t, repo, 1); got != 0 {
		t.Fatalf("显式传 0 应生效，实际 %d", got)
	}
}

// App 侧仍不暴露 sortOrder（契约不变）。
func TestAppHonors_StillNoSortOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutSrv(repo)

	postJSON(r, about.AdminBasePath+"/honors",
		`{"title":"一等奖","issuer":"x","sortOrder":99}`)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, about.HonorsPath, nil))
	if bytes.Contains(w.Body.Bytes(), []byte("sortOrder")) {
		t.Fatalf("App 侧不应暴露 sortOrder：%s", w.Body.String())
	}
}
