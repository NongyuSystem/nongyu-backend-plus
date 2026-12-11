package activity_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/activity/store"
	"nongyu-backend-plus/internal/platform"
)

func setupActivityRouter(t *testing.T) (*gin.Engine, *platform.MockClock, *mockFeedHook) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	clk := platform.NewMockClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	repo := store.NewActivityMemoryRepo(clk.Now)
	obj := platform.NewMemoryObjectStore()
	svc := activity.New(activity.Options{Repo: repo, ObjectStore: obj, Clock: clk})
	hook := &mockFeedHook{}
	svc.SetFeedHook(hook)

	userIDOf := func(c *gin.Context) (int64, bool) {
		raw := c.GetHeader("X-Test-User")
		if raw == "" {
			return 0, false
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	}

	r := gin.New()
	activity.RegisterPublic(r, svc)
	activity.RegisterSession(r, svc, userIDOf)
	activity.RegisterAdmin(r, svc, userIDOf)
	return r, clk, hook
}

func doJSON(t *testing.T, r http.Handler, method, path string, body any, userID string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if userID != "" {
		req.Header.Set("X-Test-User", userID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doMultipartFile(t *testing.T, r http.Handler, path, field, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestHTTPFullLifecycle(t *testing.T) {
	r, clk, hook := setupActivityRouter(t)

	// 1. 管理端创建活动
	createResp := doJSON(t, r, http.MethodPost, "/admin/activities", map[string]any{
		"title":         "黑客松 2026",
		"summary":       "48 小时创意挑战",
		"location":      "图书馆报告厅",
		"startsAt":      clk.Now().Add(-time.Hour).Format(time.RFC3339),
		"endsAt":        clk.Now().Add(2 * time.Hour).Format(time.RFC3339),
		"uniquePerUser": true,
		"tempSchema": []map[string]any{
			{"name": "team", "type": "text", "required": true, "label": "队名"},
			{"name": "members", "type": "int", "required": true},
		},
	}, "10")
	if createResp.Code != http.StatusCreated {
		t.Fatalf("POST /admin/activities = %d, body=%s", createResp.Code, createResp.Body.String())
	}

	// 2. 上传封面与 dist 压缩包
	covResp := doMultipartFile(t, r, "/admin/activities/1/cover", "file", "cover.png", minimalPNG)
	if covResp.Code != http.StatusOK {
		t.Fatalf("POST cover = %d, body=%s", covResp.Code, covResp.Body.String())
	}

	distZip := makeZip(t, map[string]string{
		"dist/index.html":    "<!doctype html><script src=\"./assets/app.js\"></script>",
		"dist/assets/app.js": "window.__ACT=1;",
	})
	distResp := doMultipartFile(t, r, "/admin/activities/1/dist", "file", "dist.zip", distZip)
	if distResp.Code != http.StatusOK {
		t.Fatalf("POST dist = %d, body=%s", distResp.Code, distResp.Body.String())
	}

	// 3. 发布
	pubResp := doJSON(t, r, http.MethodPost, "/admin/activities/1/publish", nil, "10")
	if pubResp.Code != http.StatusOK {
		t.Fatalf("POST publish = %d, body=%s", pubResp.Code, pubResp.Body.String())
	}
	if len(hook.published) != 1 {
		t.Fatalf("FeedHook 未触发")
	}

	// 4. 公开详情与封面流
	getResp := doJSON(t, r, http.MethodGet, "/activities/1", nil, "")
	if getResp.Code != http.StatusOK {
		t.Fatalf("GET /activities/1 = %d, body=%s", getResp.Code, getResp.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(getResp.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if detail["pageUrl"] != "/activities/1/page/" || detail["coverUrl"] != "/activities/1/cover" {
		t.Fatalf("detail URL 字段异常: %+v", detail)
	}

	coverGet := doJSON(t, r, http.MethodGet, "/activities/1/cover", nil, "")
	if coverGet.Code != http.StatusOK || coverGet.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("GET cover 异常: code=%d ct=%q", coverGet.Code, coverGet.Header().Get("Content-Type"))
	}

	// 5. /page 302 重定向与静态文件流式托管
	redir := doJSON(t, r, http.MethodGet, "/activities/1/page", nil, "")
	if redir.Code != http.StatusFound || redir.Header().Get("Location") != "/activities/1/page/" {
		t.Fatalf("GET /page 应 302 到 /activities/1/page/，实际 code=%d loc=%q", redir.Code, redir.Header().Get("Location"))
	}

	idxResp := doJSON(t, r, http.MethodGet, "/activities/1/page/", nil, "")
	if idxResp.Code != http.StatusOK || idxResp.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("GET /page/ 异常: code=%d ct=%q", idxResp.Code, idxResp.Header().Get("Content-Type"))
	}

	jsResp := doJSON(t, r, http.MethodGet, "/activities/1/page/assets/app.js", nil, "")
	if jsResp.Code != http.StatusOK || jsResp.Body.String() != "window.__ACT=1;" {
		t.Fatalf("GET app.js 异常: code=%d body=%q", jsResp.Code, jsResp.Body.String())
	}

	// 6. 未登录提交 -> 401 fail-closed
	unauth := doJSON(t, r, http.MethodPost, "/activities/1/records", map[string]any{"team": "A", "members": 3}, "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("未登录提交应返回 401，实际 %d", unauth.Code)
	}

	// 7. 登录后提交 -> 201，重复提交 -> 409
	sub1 := doJSON(t, r, http.MethodPost, "/activities/1/records", map[string]any{"team": "农屿队", "members": 4}, "100")
	if sub1.Code != http.StatusCreated {
		t.Fatalf("POST records = %d, body=%s", sub1.Code, sub1.Body.String())
	}
	subDup := doJSON(t, r, http.MethodPost, "/activities/1/records", map[string]any{"team": "农屿队2", "members": 2}, "100")
	if subDup.Code != http.StatusConflict {
		t.Fatalf("重复提交应返回 409，实际 %d, body=%s", subDup.Code, subDup.Body.String())
	}

	// 8. 我的记录与公开统计
	meResp := doJSON(t, r, http.MethodGet, "/activities/1/records/me", nil, "100")
	if meResp.Code != http.StatusOK {
		t.Fatalf("GET records/me = %d", meResp.Code)
	}
	statsResp := doJSON(t, r, http.MethodGet, "/activities/1/records/stats", nil, "")
	if statsResp.Code != http.StatusOK {
		t.Fatalf("GET stats = %d", statsResp.Code)
	}
	var st activity.RecordStats
	if err := json.Unmarshal(statsResp.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if st.Total != 1 || st.UniqueUsers != 1 {
		t.Fatalf("stats 不符: %+v", st)
	}

	// 9. 管理端查询并清空临时表记录
	admRecs := doJSON(t, r, http.MethodGet, "/admin/activities/1/records", nil, "10")
	if admRecs.Code != http.StatusOK {
		t.Fatalf("GET admin records = %d", admRecs.Code)
	}
	clrResp := doJSON(t, r, http.MethodDelete, "/admin/activities/1/records", nil, "10")
	if clrResp.Code != http.StatusNoContent {
		t.Fatalf("DELETE admin records = %d", clrResp.Code)
	}
	statsAfter := doJSON(t, r, http.MethodGet, "/activities/1/records/stats", nil, "")
	_ = json.Unmarshal(statsAfter.Body.Bytes(), &st)
	if st.Total != 0 {
		t.Fatalf("清空后 total 应为 0，实际 %+v", st)
	}

	// 10. 下架后公开接口不可见，随后删除
	unpub := doJSON(t, r, http.MethodPost, "/admin/activities/1/unpublish", nil, "10")
	if unpub.Code != http.StatusOK {
		t.Fatalf("POST unpublish = %d", unpub.Code)
	}
	if gone := doJSON(t, r, http.MethodGet, "/activities/1/page/", nil, ""); gone.Code != http.StatusNotFound {
		t.Fatalf("下架后 /page/ 应返回 404，实际 %d", gone.Code)
	}
	if del := doJSON(t, r, http.MethodDelete, "/admin/activities/1", nil, "10"); del.Code != http.StatusNoContent {
		t.Fatalf("DELETE activity = %d", del.Code)
	}
}
