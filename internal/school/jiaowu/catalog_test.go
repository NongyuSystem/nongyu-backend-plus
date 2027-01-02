package jiaowu_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school/jiaowu"
	"nongyu-backend-plus/internal/school/jiaowu/store"
)

func TestCatalog_SyncQueryAndMeta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := jiaowu.New(nil)
	svc.BindCatalogRepo(store.NewCatalogMemoryRepo())

	r := gin.New()
	jiaowu.RegisterCatalog(r, svc)
	jiaowu.RegisterCatalogAdmin(r, svc)

	// 1. 批量同步 3 条课程（含不同校区/分类/余容）。
	syncBody := `{
		"semester": "2026-2027-1",
		"items": [
			{"courseCode":"1001","courseName":"高等数学A","teacher":"张老师","department":"理学院","campus":"雅安","category":"必修课","courseType":"必修","scheduleTime":"1-1,1-2","weekRange":"1-16","plannedCount":100,"selectedCount":80,"remainingCount":20},
			{"courseCode":"1002","courseName":"大学英语","teacher":"李老师","department":"外语学院","campus":"成都","category":"必修课","courseType":"必修","scheduleTime":"2-3,2-4","weekRange":"1-16","plannedCount":60,"selectedCount":60,"remainingCount":0},
			{"courseCode":"1003","courseName":"摄影鉴赏","teacher":"王老师","department":"艺术学院","campus":"雅安","category":"公共选修课","courseType":"公选","scheduleTime":"5-9,5-10","weekRange":"1-12","plannedCount":80,"selectedCount":40,"remainingCount":40}
		]
	}`
	reqSync := httptest.NewRequest(http.MethodPost, "/admin/jiaowu/catalog/sync", bytes.NewBufferString(syncBody))
	reqSync.Header.Set("Content-Type", "application/json")
	wSync := httptest.NewRecorder()
	r.ServeHTTP(wSync, reqSync)
	if wSync.Code != http.StatusOK {
		t.Fatalf("sync 应 200，实际 %d body=%s", wSync.Code, wSync.Body.String())
	}

	// 2. 筛选：雅安 + 仅看有余容。
	wList := doCatalogGet(r, "/school/jiaowu/catalog?campus=雅安&onlyAvailable=1")
	if wList.Code != http.StatusOK {
		t.Fatalf("list 应 200，实际 %d", wList.Code)
	}
	var page jiaowu.CatalogPage
	if err := json.Unmarshal(wList.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Semester != "2026-2027-1" || page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("筛选结果不符：%+v", page)
	}

	// 3. 关键字搜索教师。
	wSearch := doCatalogGet(r, "/school/jiaowu/catalog?q=李老师")
	var sp jiaowu.CatalogPage
	if err := json.Unmarshal(wSearch.Body.Bytes(), &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Total != 1 || sp.Items[0].CourseCode != "1002" {
		t.Fatalf("搜索结果不符：%+v", sp)
	}

	// 4. 元数据。
	wMeta := doCatalogGet(r, "/school/jiaowu/catalog/meta")
	if wMeta.Code != http.StatusOK {
		t.Fatalf("meta 应 200，实际 %d", wMeta.Code)
	}
	var meta jiaowu.CatalogMeta
	if err := json.Unmarshal(wMeta.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Total != 3 || len(meta.Campuses) != 2 || len(meta.Categories) != 2 {
		t.Fatalf("meta 不符：%+v", meta)
	}

	// 5. replaceSemester 替换。
	replaceBody := `{"semester":"2026-2027-1","replaceSemester":true,"items":[{"courseCode":"2001","courseName":"新课","campus":"都江堰","category":"慕课","remainingCount":5}]}`
	reqRep := httptest.NewRequest(http.MethodPost, "/admin/jiaowu/catalog/sync", bytes.NewBufferString(replaceBody))
	reqRep.Header.Set("Content-Type", "application/json")
	wRep := httptest.NewRecorder()
	r.ServeHTTP(wRep, reqRep)
	if wRep.Code != http.StatusOK {
		t.Fatalf("replace sync 应 200，实际 %d", wRep.Code)
	}
	wAfter := doCatalogGet(r, "/school/jiaowu/catalog")
	var after jiaowu.CatalogPage
	_ = json.Unmarshal(wAfter.Body.Bytes(), &after)
	if after.Total != 1 || after.Items[0].CourseCode != "2001" {
		t.Fatalf("替换后应只剩 2001，got=%+v", after)
	}
}

func doCatalogGet(r http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
