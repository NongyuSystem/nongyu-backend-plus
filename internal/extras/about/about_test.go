package about_test

// 「关于农屿」域的守护测试。
//
// 重点守四件事：
//  1. 分组与排序的口径（大版本倒序、组内人工权重优先）——这是客户端
//     「历史」页最直接的观感错误来源；
//  2. current 标记只在 versionCode 与发布域最新版一致时出现，且 0 不误标；
//  3. 空集合返回 [] 而不是 null（客户端要直接 map，不想要空判断）；
//  4. 必需条款在前、可选在后——客户端的「必需不可关闭」依赖这个顺序。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/extras/about"
	aboutstore "nongyu-backend-plus/internal/extras/about/store"
)

func init() { gin.SetMode(gin.TestMode) }

// newTestServer 构造一个只挂 about 路由的测试引擎。
func newTestServer(t *testing.T, repo about.Repo, latestCode int64) *gin.Engine {
	t.Helper()
	r := gin.New()
	svc := about.New(about.Options{Repo: repo})
	about.RegisterSession(r, svc, func(*gin.Context) (int64, bool) {
		if latestCode == 0 {
			return 0, false
		}
		return latestCode, true
	})
	about.RegisterAdmin(r, svc)
	return r
}

func doGet(r http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// ---------- 纯函数：分组与排序 ----------

func TestGroupHistory_OrdersMajorDescAndNewestVersionFirst(t *testing.T) {
	rows := []about.HistoryRecord{
		{MajorTitle: "v0.0 系列", MajorSort: 0, VersionCode: 65, VersionName: "0.0.65test",
			Title: "内测一", Notes: []string{"a"}, ReleasedAt: "2025-03-01", SortOrder: 1},
		{MajorTitle: "v0.5 系列", MajorSort: 5, VersionCode: 12, VersionName: "0.5.1",
			Title: "首个大版本", ReleasedAt: "2025-06-01", SortOrder: 2},
		{MajorTitle: "v0.5 系列", MajorSort: 5, VersionCode: 3, VersionName: "0.5.0",
			Title: "奠基", ReleasedAt: "2025-05-01", SortOrder: 5},
	}

	groups := about.GroupHistory(rows, 0)
	if len(groups) != 2 {
		t.Fatalf("应分成 2 组，实际 %d", len(groups))
	}
	if groups[0].MajorTitle != "v0.5 系列" {
		t.Fatalf("大版本号大的应在前，首组是 %q", groups[0].MajorTitle)
	}
	// 组内按 versionCode 倒序：0.5.1 在 0.5.0 之前，即使后者人工权重更高。
	// 当前版本标记跟着 versionCode 走，这条顺序错了会让「历史」页顶部
	// 显示的不是用户手上这一版。
	if groups[0].Items[0].VersionName != "0.5.1" {
		t.Fatalf("组内应按版本码倒序，首条是 %q", groups[0].Items[0].VersionName)
	}
	// 组的 ReleasedAt 取时间上最新的那条。
	if groups[0].ReleasedAt != "2025-06-01" {
		t.Fatalf("组的 releasedAt 应取最新发布时间，实际 %q", groups[0].ReleasedAt)
	}
	// notes 为 nil 时必须补成空数组，不能下发 null。
	if groups[0].Items[0].Notes == nil {
		t.Fatal("notes 不能是 nil（客户端会直接渲染成列表）")
	}
}

func TestGroupHistory_MarksCurrentAndIgnoresZero(t *testing.T) {
	rows := []about.HistoryRecord{
		{MajorTitle: "v1", MajorSort: 1, VersionCode: 7, VersionName: "1.0.7", SortOrder: 1},
		{MajorTitle: "v1", MajorSort: 1, VersionCode: 6, VersionName: "1.0.6", SortOrder: 2},
	}

	groups := about.GroupHistory(rows, 7)
	if !groups[0].Items[0].Current {
		t.Fatal("versionCode 与最新版一致的条目应标 current")
	}
	if groups[0].Items[1].Current {
		t.Fatal("非最新条目不应标 current")
	}

	// currentVersionCode=0 表示「查不到最新版」，任何条目都不应被误标。
	for _, it := range about.GroupHistory(rows, 0)[0].Items {
		if it.Current {
			t.Fatalf("最新版未知时 %s 不应标 current", it.VersionName)
		}
	}
}

func TestGroupHistory_EmptyReturnsEmptySlice(t *testing.T) {
	g := about.GroupHistory(nil, 1)
	if g == nil || len(g) != 0 {
		t.Fatalf("空入参应返回空切片，实际 %#v", g)
	}
}

func TestGroupHistory_BlankMajorTitleFallsBack(t *testing.T) {
	rows := []about.HistoryRecord{{MajorTitle: "  ", VersionCode: 1, VersionName: "0.0.1"}}
	g := about.GroupHistory(rows, 0)
	if len(g) != 1 || g[0].MajorTitle != "其他" {
		t.Fatalf("空大版本名应归到「其他」，实际 %#v", g)
	}
}

// ---------- HTTP：App 侧 ----------

func TestHistoryEndpoint_EmptyIs200WithEmptyArray(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	w := doGet(r, "/about/history?applicationId=com.nongyu.app")
	if w.Code != http.StatusOK {
		t.Fatalf("空历史应返回 200，实际 %d", w.Code)
	}
	var body struct {
		CurrentVersionCode int64             `json:"currentVersionCode"`
		Groups             []json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v，body=%s", err, w.Body.String())
	}
	if body.Groups == nil {
		t.Fatalf("groups 必须是 [] 而不是 null，body=%s", w.Body.String())
	}
	if body.CurrentVersionCode != 0 {
		t.Fatalf("没有最新版时 currentVersionCode 应为 0，实际 %d", body.CurrentVersionCode)
	}
}

func TestHistoryEndpoint_IncludesCurrentFromReleaseDomain(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	repo.Seed([]about.HistoryRecord{
		{MajorTitle: "v0.0 系列", MajorSort: 0, VersionCode: 10402, VersionName: "0.0.10402"},
	}, nil, nil, nil)
	r := newTestServer(t, repo, 10402)

	w := doGet(r, "/about/history?applicationId=com.nongyu.app")
	if !strings.Contains(w.Body.String(), `"current":true`) {
		t.Fatalf("应标出当前版本，body=%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"currentVersionCode":10402`) {
		t.Fatalf("应回带 currentVersionCode，body=%s", w.Body.String())
	}
}

func TestHonorsAndContributors_EmptyIs200(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	for _, path := range []string{"/about/honors", "/about/contributors", "/about/agreements"} {
		w := doGet(r, path)
		if w.Code != http.StatusOK {
			t.Fatalf("%s 空内容应返回 200，实际 %d", path, w.Code)
		}
		if !strings.Contains(w.Body.String(), `"items":[]`) {
			t.Fatalf("%s 的 items 必须是 [] 而不是 null，body=%s", path, w.Body.String())
		}
	}
}

func TestContributors_IOTGroupComesFirst(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	// 故意先插同学、后插工作室，排序不能依赖插入顺序。
	repo.Seed(nil, nil, []about.Contributor{
		{Group: about.ContributorGroupStudent, Name: "同学甲", Role: "测试", SortOrder: 0},
		{Group: about.ContributorGroupIOT, Name: "成员乙", Role: "后端", SortOrder: 9},
		{Group: about.ContributorGroupStudent, Name: "同学丙", Role: "前端", SortOrder: 1},
	}, nil)
	r := newTestServer(t, repo, 0)

	w := doGet(r, "/about/contributors")
	var body struct {
		Items []about.Contributor `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if len(body.Items) != 3 {
		t.Fatalf("应有 3 人，实际 %d", len(body.Items))
	}
	if body.Items[0].Group != about.ContributorGroupIOT {
		t.Fatalf("IOT 工作室必须排在最前，实际首位是 %q", body.Items[0].Group)
	}
	if body.Items[1].Name != "同学甲" || body.Items[2].Name != "同学丙" {
		t.Fatalf("同组内应按 sortOrder 升序，实际 %s / %s", body.Items[1].Name, body.Items[2].Name)
	}
}

func TestAgreements_RequiredFirstAndOptionalLast(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	repo.Seed(nil, nil, nil, []about.Agreement{
		{Key: "push", Title: "通知", Kind: about.AgreementKindOptional, Version: "1"},
		{Key: "terms", Title: "协议", Kind: about.AgreementKindRequired, Version: "1"},
		{Key: "analytics", Title: "统计", Kind: about.AgreementKindOptional, Version: "1"},
		{Key: "privacy", Title: "隐私", Kind: about.AgreementKindRequired, Version: "1"},
	})
	r := newTestServer(t, repo, 0)

	w := doGet(r, "/about/agreements")
	var body struct {
		Items []about.Agreement `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if len(body.Items) != 4 {
		t.Fatalf("应有 4 条，实际 %d", len(body.Items))
	}
	if body.Items[0].Kind != about.AgreementKindRequired || body.Items[1].Kind != about.AgreementKindRequired {
		t.Fatalf("必需条款必须在前，实际顺序：%s/%s", body.Items[0].Kind, body.Items[1].Kind)
	}
	if body.Items[2].Kind != about.AgreementKindOptional || body.Items[3].Kind != about.AgreementKindOptional {
		t.Fatalf("可选条款必须在后，实际顺序：%s/%s", body.Items[2].Kind, body.Items[3].Kind)
	}
}

// ---------- HTTP：管理端写入 ----------

func postJSON(r http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestAdminCreateContributor_RejectsUnknownGroup(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	w := postJSON(r, "/admin/about/contributors",
		`{"group":"别的分组","name":"某人","role":"后端"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("未知分组应被拒（400），实际 %d，body=%s", w.Code, w.Body.String())
	}
	// 拒绝后不得落库。
	list := doGet(r, "/about/contributors")
	if !strings.Contains(list.Body.String(), `"items":[]`) {
		t.Fatalf("被拒的写入不应落库，body=%s", list.Body.String())
	}
}

func TestAdminCreateHistory_ThenVisibleInAppSide(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	w := postJSON(r, "/admin/about/history",
		`{"majorTitle":"v0.6 系列","majorSort":6,"versionName":"0.6.0","versionCode":200,
		  "title":"新增关于页","notes":["历史","荣誉"],"releasedAt":"2026-12-01"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("应创建成功（201），实际 %d，body=%s", w.Code, w.Body.String())
	}
	got := doGet(r, "/about/history?applicationId=com.nongyu.app")
	if !strings.Contains(got.Body.String(), `"新增关于页"`) {
		t.Fatalf("写入后 App 侧应能读到，body=%s", got.Body.String())
	}
}

func TestAdminUpsertAgreement_IsIdempotentByKey(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/admin/about/agreements/privacy", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	if w := put(`{"title":"隐私政策","kind":"required","content":"第一版","version":"1"}`); w.Code != http.StatusOK {
		t.Fatalf("首次写入应成功，实际 %d，body=%s", w.Code, w.Body.String())
	}
	if w := put(`{"title":"隐私政策","kind":"required","content":"第二版","version":"2"}`); w.Code != http.StatusOK {
		t.Fatalf("覆盖写入应成功，实际 %d，body=%s", w.Code, w.Body.String())
	}

	got := doGet(r, "/about/agreements")
	var body struct {
		Items []about.Agreement `json:"items"`
	}
	if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if len(body.Items) != 1 {
		t.Fatalf("按 key 幂等：应只有 1 条，实际 %d", len(body.Items))
	}
	if body.Items[0].Content != "第二版" || body.Items[0].Version != "2" {
		t.Fatalf("应覆盖为最新版本，实际 %+v", body.Items[0])
	}
}

func TestAdminUpsertAgreement_RejectsBadKeyAndKind(t *testing.T) {
	repo := aboutstore.NewAboutMemoryRepo()
	r := newTestServer(t, repo, 0)

	put := func(key, body string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/admin/about/agreements/"+key, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := put("Bad_Key", `{"title":"x","kind":"required","version":"1"}`); code != http.StatusBadRequest {
		t.Fatalf("非法 key 应被拒（400），实际 %d", code)
	}
	if code := put("ok-key", `{"title":"x","kind":"mandatory","version":"1"}`); code != http.StatusBadRequest {
		t.Fatalf("非法 kind 应被拒（400），实际 %d", code)
	}
	if code := put("ok-key", `{"title":"x","kind":"optional","version":""}`); code != http.StatusBadRequest {
		t.Fatalf("空 version 应被拒（400），实际 %d", code)
	}
}

// ---------- 服务层校验 ----------

func TestGroupOrder_IOTFirst(t *testing.T) {
	if about.GroupOrder(about.ContributorGroupIOT) >= about.GroupOrder(about.ContributorGroupStudent) {
		t.Fatal("IOT 工作室的排序权重必须小于广大同学")
	}
}

func TestService_HistoryPropagatesRepoError(t *testing.T) {
	svc := about.New(about.Options{Repo: failingRepo{}})
	if _, err := svc.History(context.Background(), 1); err == nil {
		t.Fatal("仓储报错时 History 必须返回错误，不能静默返回空历史")
	}
}

type failingRepo struct{}

func (failingRepo) HistoryItems(context.Context) ([]about.HistoryRecord, error) {
	return nil, errBoom
}
func (failingRepo) CreateHistoryItem(context.Context, *about.HistoryRecord) error { return errBoom }
func (failingRepo) Honors(context.Context) ([]about.Honor, error)                 { return nil, errBoom }
func (failingRepo) CreateHonor(context.Context, *about.Honor) error               { return errBoom }
func (failingRepo) Contributors(context.Context) ([]about.Contributor, error)     { return nil, errBoom }
func (failingRepo) CreateContributor(context.Context, *about.Contributor) error   { return errBoom }
func (failingRepo) UpdateHistoryItem(context.Context, *about.HistoryRecord) error { return errBoom }
func (failingRepo) UpdateHonor(context.Context, *about.Honor) error               { return errBoom }
func (failingRepo) UpdateContributor(context.Context, *about.Contributor) error   { return errBoom }
func (failingRepo) DeleteHistoryItem(context.Context, int64) error                { return errBoom }
func (failingRepo) DeleteHonor(context.Context, int64) error                      { return errBoom }
func (failingRepo) DeleteContributor(context.Context, int64) error                { return errBoom }
func (failingRepo) Agreements(context.Context) ([]about.Agreement, error)         { return nil, errBoom }
func (failingRepo) UpsertAgreement(context.Context, *about.Agreement) error       { return errBoom }

var errBoom = errStr("boom")

type errStr string

func (e errStr) Error() string { return string(e) }
