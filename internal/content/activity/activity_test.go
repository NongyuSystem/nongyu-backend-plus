package activity_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/activity/store"
	"nongyu-backend-plus/internal/platform"
)

// minimalPNG 是一个合法的 1x1 PNG 文件头，足以通过 http.DetectContentType("image/png")。
var minimalPNG = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip Create %s: %v", name, err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatalf("zip Write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
	return buf.Bytes()
}

type mockFeedHook struct {
	published []activity.FeedEvent
	removed   []int64
}

func (m *mockFeedHook) ActivityPublished(_ context.Context, ev activity.FeedEvent) {
	m.published = append(m.published, ev)
}

func (m *mockFeedHook) ActivityRemoved(_ context.Context, id int64) {
	m.removed = append(m.removed, id)
}

func TestTempTableNameAndSchemaValidation(t *testing.T) {
	if got := activity.TempTableName(42); got != "act_tmp_42" {
		t.Fatalf("TempTableName(42) = %q, want act_tmp_42", got)
	}
	if got := activity.TempTableName(0); got != "" {
		t.Fatalf("TempTableName(0) = %q, want empty", got)
	}
	if !activity.ValidTempTableName("act_tmp_1") || !activity.ValidTempTableName("act_tmp_999") {
		t.Fatal("合法表名被误拒")
	}
	for _, bad := range []string{"", "act_tmp_0", "act_tmp_1; DROP TABLE activities", "users", "act_tmp_-1"} {
		if activity.ValidTempTableName(bad) {
			t.Fatalf("非法表名 %q 不应通过校验", bad)
		}
	}

	// 合法 6 种类型全部通过
	valid := []activity.FieldSpec{
		{Name: "student_name", Type: activity.FieldText, Required: true, Label: "姓名"},
		{Name: "age", Type: activity.FieldInt, Required: true},
		{Name: "score", Type: activity.FieldFloat},
		{Name: "agree", Type: activity.FieldBool, Required: true},
		{Name: "meta", Type: activity.FieldJSON},
		{Name: "checkin_at", Type: activity.FieldTimestamp},
	}
	if err := activity.ValidateTempSchema(valid); err != nil {
		t.Fatalf("合法 schema 不应报错: %v", err)
	}

	// 系统保留列必须拦截
	for _, reserved := range []string{"id", "user_id", "created_at", "updated_at"} {
		err := activity.ValidateTempSchema([]activity.FieldSpec{{Name: reserved, Type: activity.FieldText}})
		if code, ok := apperr.CodeOf(err); !ok || code != apperr.CodeValidationFailed {
			t.Fatalf("保留列 %q 应返回 CodeValidationFailed，实际 %v", reserved, err)
		}
	}

	// SQL 注入字符 / 大写 / 重复 / 越界
	badSchemas := [][]activity.FieldSpec{
		{{Name: "a; DROP TABLE x", Type: activity.FieldText}},
		{{Name: "BadName", Type: activity.FieldText}},
		{{Name: "1abc", Type: activity.FieldText}},
		{{Name: "dup", Type: activity.FieldText}, {Name: "dup", Type: activity.FieldInt}},
		{{Name: "x", Type: activity.FieldType("varchar(255)")}},
		{{Name: "x", Type: activity.FieldText, Label: strings.Repeat("字", 65)}},
	}
	for i, s := range badSchemas {
		if err := activity.ValidateTempSchema(s); err == nil {
			t.Fatalf("badSchemas[%d] 应被拒绝", i)
		}
	}

	tooMany := make([]activity.FieldSpec, activity.MaxTempSchemaFields+1)
	for i := range tooMany {
		tooMany[i] = activity.FieldSpec{Name: "f_" + string(rune('a'+i%26)) + "_" + string(rune('a'+i/26)), Type: activity.FieldText}
	}
	if err := activity.ValidateTempSchema(tooMany); err == nil {
		t.Fatal("超过 32 个字段应被拒绝")
	}
}

func TestValidateRecordPayload(t *testing.T) {
	fields := []activity.FieldSpec{
		{Name: "name", Type: activity.FieldText, Required: true},
		{Name: "count", Type: activity.FieldInt, Required: true},
		{Name: "ratio", Type: activity.FieldFloat},
		{Name: "ok", Type: activity.FieldBool},
		{Name: "tags", Type: activity.FieldJSON},
		{Name: "at", Type: activity.FieldTimestamp},
	}

	// 正常归一化（JSON 反序列化出来的 float64 整数应归一成 int64）
	norm, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name":  "张三",
		"count": float64(7),
		"ratio": 0.75,
		"ok":    true,
		"tags":  []any{"a", "b"},
		"at":    "2026-12-10T10:00:00Z",
	})
	if err != nil {
		t.Fatalf("合法载荷校验失败: %v", err)
	}
	if v, ok := norm["count"].(int64); !ok || v != 7 {
		t.Fatalf("count 应归一为 int64(7)，实际 %T(%v)", norm["count"], norm["count"])
	}
	if _, ok := norm["at"].(time.Time); !ok {
		t.Fatalf("at 应归一为 time.Time，实际 %T", norm["at"])
	}

	// 未知字段必须 fail-closed
	if _, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name": "张三", "count": 1, "evil": "inject",
	}); err == nil {
		t.Fatal("未声明字段应被拒绝")
	}

	// 必填 text 空串应拒绝
	if _, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name": "", "count": 1,
	}); err == nil {
		t.Fatal("必填 text 为空串应被拒绝")
	}

	// float NaN / Inf 应拒绝
	if _, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name": "张三", "count": 1, "ratio": math.NaN(),
	}); err == nil {
		t.Fatal("NaN 应被拒绝")
	}
	if _, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name": "张三", "count": 1, "ratio": math.Inf(1),
	}); err == nil {
		t.Fatal("Inf 应被拒绝")
	}

	// 非整数传给 int 字段应拒绝
	if _, err := activity.ValidateRecordPayload(fields, map[string]any{
		"name": "张三", "count": 1.5,
	}); err == nil {
		t.Fatal("小数传给 int 字段应被拒绝")
	}
}

func TestDistAndCoverUpload(t *testing.T) {
	ctx := context.Background()
	clk := platform.NewMockClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	repo := store.NewActivityMemoryRepo(clk.Now)
	obj := platform.NewMemoryObjectStore()
	svc := activity.New(activity.Options{Repo: repo, ObjectStore: obj, Clock: clk})

	a, err := svc.Create(ctx, activity.CreateInput{
		Title:    "校园音乐节",
		StartsAt: clk.Now().Add(-time.Hour),
		EndsAt:   clk.Now().Add(time.Hour),
	}, 1)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 封面：非法类型（文本伪装成 .jpg）应被 415 拦截
	if _, err := svc.UploadCover(ctx, a.ID, strings.NewReader("not an image"), 12, "fake.jpg"); err == nil {
		t.Fatal("伪装图片应被拒绝")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeUnsupportedMedia {
		t.Fatalf("期望 CodeUnsupportedMedia，实际 %v", code)
	}

	// 封面：超 5MB 应被 413 拦截
	oversized := bytes.Repeat([]byte{'a'}, activity.MaxCoverBytes+1)
	if _, err := svc.UploadCover(ctx, a.ID, bytes.NewReader(oversized), int64(len(oversized)), "big.png"); err == nil {
		t.Fatal("超限封面应被拒绝")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeAttachmentTooLarge {
		t.Fatalf("期望 CodeAttachmentTooLarge，实际 %v", code)
	}

	// 封面：合法 PNG 上传成功
	covRes, err := svc.UploadCover(ctx, a.ID, bytes.NewReader(minimalPNG), int64(len(minimalPNG)), "banner.png")
	if err != nil {
		t.Fatalf("UploadCover: %v", err)
	}
	if !strings.HasPrefix(covRes.CoverObjectKey, "activities/1/cover/") || !strings.HasSuffix(covRes.CoverObjectKey, ".png") {
		t.Fatalf("CoverObjectKey 格式不符: %q", covRes.CoverObjectKey)
	}

	// Dist：Zip Slip 拦截
	slipZip := makeZip(t, map[string]string{
		"index.html":  "<h1>ok</h1>",
		"../evil.txt": "pwned",
	})
	if _, err := svc.UploadDist(ctx, a.ID, slipZip); err == nil {
		t.Fatal("Zip Slip 应被拦截")
	}

	// Dist：缺少 index.html 拒收
	noIndexZip := makeZip(t, map[string]string{
		"assets/app.js": "console.log(1)",
	})
	if _, err := svc.UploadDist(ctx, a.ID, noIndexZip); err == nil {
		t.Fatal("缺少 index.html 应被拒收")
	}

	// Dist：自动剥离单一顶层目录 dist/ 并跳过 __MACOSX/
	wrappedZip := makeZip(t, map[string]string{
		"dist/index.html":       "<h1>hello</h1>",
		"dist/assets/app.js":    "console.log('ok')",
		"__MACOSX/._index.html": "junk",
	})
	distRes, err := svc.UploadDist(ctx, a.ID, wrappedZip)
	if err != nil {
		t.Fatalf("UploadDist(wrapped): %v", err)
	}
	if distRes.DistPrefix != "activities/1/dist/" || distRes.FileCount != 2 {
		t.Fatalf("distRes 不符: %+v", distRes)
	}

	// 未发布时 OpenDistFile 返回 NotFound
	if _, _, err := svc.OpenDistFile(ctx, a.ID, "/"); err == nil {
		t.Fatal("草稿活动页面不应公开可读")
	}

	// 发布后可读 index.html 与 assets/app.js
	if _, err := svc.Publish(ctx, a.ID); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	rc, ct, err := svc.OpenDistFile(ctx, a.ID, "")
	if err != nil {
		t.Fatalf("OpenDistFile index: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "<h1>hello</h1>" || ct != "text/html; charset=utf-8" {
		t.Fatalf("index.html 内容或类型不符: body=%q ct=%q", string(body), ct)
	}
}

func TestLifecycleFeedHookAndRecords(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	clk := platform.NewMockClock(start.Add(-time.Hour)) // 尚未开始
	repo := store.NewActivityMemoryRepo(clk.Now)
	obj := platform.NewMemoryObjectStore()
	svc := activity.New(activity.Options{Repo: repo, ObjectStore: obj, Clock: clk})
	hook := &mockFeedHook{}
	svc.SetFeedHook(hook)

	a, err := svc.Create(ctx, activity.CreateInput{
		Title:         "冬季长跑报名",
		Summary:       "环校 5 公里",
		Location:      "南操场",
		StartsAt:      start,
		EndsAt:        end,
		UniquePerUser: true,
		TempSchema: []activity.FieldSpec{
			{Name: "nickname", Type: activity.FieldText, Required: true},
			{Name: "pace", Type: activity.FieldInt},
		},
	}, 99)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a.TempTableName != "act_tmp_1" || !repo.HasTempTable("act_tmp_1") {
		t.Fatalf("应自动创建临时表 act_tmp_1，实际 %q", a.TempTableName)
	}

	_, _ = svc.UploadCover(ctx, a.ID, bytes.NewReader(minimalPNG), int64(len(minimalPNG)), "c.png")

	if _, err := svc.Publish(ctx, a.ID); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(hook.published) != 1 || hook.published[0].CoverURL != "/activities/1/cover" {
		t.Fatalf("Publish 应触发 FeedHook 并带 CoverURL，实际 %+v", hook.published)
	}

	// 未开始 -> 403
	if _, err := svc.SubmitRecord(ctx, a.ID, 1001, map[string]any{"nickname": "小明"}); err == nil {
		t.Fatal("活动未开始应返回 Forbidden")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeForbidden {
		t.Fatalf("期望 CodeForbidden，实际 %v", code)
	}

	// 进入时间窗 -> 提交成功
	clk.Set(start.Add(time.Hour))
	rec, err := svc.SubmitRecord(ctx, a.ID, 1001, map[string]any{"nickname": "小明", "pace": float64(5)})
	if err != nil {
		t.Fatalf("SubmitRecord: %v", err)
	}
	if rec.ID != 1 || rec.Data["pace"] != int64(5) {
		t.Fatalf("提交结果异常: %+v", rec)
	}

	// uniquePerUser 重复提交 -> 409 Conflict
	if _, err := svc.SubmitRecord(ctx, a.ID, 1001, map[string]any{"nickname": "小明2"}); err == nil {
		t.Fatal("uniquePerUser 重复提交应返回 Conflict")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeConflict {
		t.Fatalf("期望 CodeConflict，实际 %v", code)
	}

	// 已结束 -> 403
	clk.Set(end.Add(time.Minute))
	if _, err := svc.SubmitRecord(ctx, a.ID, 1002, map[string]any{"nickname": "小红"}); err == nil {
		t.Fatal("活动已结束应返回 Forbidden")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeForbidden {
		t.Fatalf("期望 CodeForbidden，实际 %v", code)
	}

	// Unpublish -> FeedHook.ActivityRemoved
	if _, err := svc.Unpublish(ctx, a.ID); err != nil {
		t.Fatalf("Unpublish: %v", err)
	}
	if len(hook.removed) != 1 || hook.removed[0] != a.ID {
		t.Fatalf("Unpublish 应触发 ActivityRemoved，实际 %+v", hook.removed)
	}

	// Delete -> 软删 + FeedHook.ActivityRemoved + DROP TABLE
	if err := svc.Delete(ctx, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(hook.removed) != 2 {
		t.Fatalf("Delete 应再次触发 ActivityRemoved，实际 %+v", hook.removed)
	}
	if repo.HasTempTable("act_tmp_1") {
		t.Fatal("Delete 后临时表 act_tmp_1 应被销毁")
	}
}
