package about_test

// about 管理端删除端点的守护测试。
//
// 重点守：
//  1. 删除真的从仓储移除（App 侧清单/荣誉/人员不再出现）；
//  2. 删除不存在的 id 返回 404（而不是静默 200）；
//  3. id 非法返回 400。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/extras/about"
	"nongyu-backend-plus/internal/extras/about/store"
)

func newAboutAdminServer(repo about.Repo) *gin.Engine {
	r := gin.New()
	svc := about.New(about.Options{Repo: repo})
	about.RegisterSession(r, svc, nil)
	about.RegisterAdmin(r, svc)
	return r
}

func del(r http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, bytes.NewBufferString("")))
	return w
}

func TestDeleteHonor_RemovesIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutAdminServer(repo)

	// 先建一条荣誉。
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, about.AdminBasePath+"/honors",
		bytes.NewBufferString(`{"title":"一等奖","issuer":"省教育厅"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("创建失败 %d %s", w.Code, w.Body.String())
	}

	// App 侧应能看到。
	list := httptest.NewRecorder()
	r.ServeHTTP(list, httptest.NewRequest(http.MethodGet, about.HonorsPath, nil))
	if !strings.Contains(list.Body.String(), "一等奖") {
		t.Fatalf("创建后应能看到，body=%s", list.Body.String())
	}

	// 删除 id=1。
	if w := del(r, about.AdminBasePath+"/honors/1"); w.Code != http.StatusOK {
		t.Fatalf("删除应 200，实际 %d %s", w.Code, w.Body.String())
	}
	list = httptest.NewRecorder()
	r.ServeHTTP(list, httptest.NewRequest(http.MethodGet, about.HonorsPath, nil))
	if strings.Contains(list.Body.String(), "一等奖") {
		t.Fatalf("删除后不应再出现，body=%s", list.Body.String())
	}
}

func TestDeleteContributor_NotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newAboutAdminServer(store.NewAboutMemoryRepo())
	if w := del(r, about.AdminBasePath+"/contributors/999"); w.Code != http.StatusNotFound {
		t.Fatalf("删除不存在的 id 应 404，实际 %d", w.Code)
	}
}

func TestUpdateHonor_ReflectsInAppSide(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := store.NewAboutMemoryRepo()
	r := newAboutAdminServer(repo)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, about.AdminBasePath+"/honors",
		bytes.NewBufferString(`{"title":"旧标题","issuer":"教育厅"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, about.AdminBasePath+"/honors/1",
		bytes.NewBufferString(`{"title":"新标题","issuer":"教育厅"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("更新应 200，实际 %d %s", w.Code, w.Body.String())
	}

	list := httptest.NewRecorder()
	r.ServeHTTP(list, httptest.NewRequest(http.MethodGet, about.HonorsPath, nil))
	if !strings.Contains(list.Body.String(), "新标题") || strings.Contains(list.Body.String(), "旧标题") {
		t.Fatalf("更新后应只看到新标题，body=%s", list.Body.String())
	}
}

func TestUpdateContributor_RejectsBadGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newAboutAdminServer(store.NewAboutMemoryRepo())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, about.AdminBasePath+"/contributors/1",
		bytes.NewBufferString(`{"name":"某人","group":"未知分组"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法分组应 400，实际 %d", w.Code)
	}
}

func TestDeleteHistory_BadID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := newAboutAdminServer(store.NewAboutMemoryRepo())
	if w := del(r, about.AdminBasePath+"/history/abc"); w.Code != http.StatusBadRequest {
		t.Fatalf("非法 id 应 400，实际 %d", w.Code)
	}
}
