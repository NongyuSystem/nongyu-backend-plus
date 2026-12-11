package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/activity/store"
	"nongyu-backend-plus/internal/platform/pg"
)

var activitySchemaSeq atomic.Int64

func fixedNow() time.Time {
	return time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
}

// runRepoContract 在内存与真实 PG 两个实现上跑同一套契约断言（含动态建表、6 种列类型读写、
// 唯一约束 23505→409、统计、TRUNCATE RESTART IDENTITY、DROP TABLE）。
func runRepoContract(t *testing.T, repo activity.Repo, checkTableExists func(t *testing.T, tableName string) bool) {
	t.Helper()
	ctx := context.Background()

	fields := []activity.FieldSpec{
		{Name: "student_name", Type: activity.FieldText, Required: true, Label: "姓名"},
		{Name: "age", Type: activity.FieldInt, Required: true},
		{Name: "gpa", Type: activity.FieldFloat},
		{Name: "checked", Type: activity.FieldBool},
		{Name: "meta", Type: activity.FieldJSON},
		{Name: "signed_at", Type: activity.FieldTimestamp},
	}

	starts := fixedNow()
	ends := fixedNow().Add(6 * time.Hour)
	a := &activity.Activity{
		Title:         "迎新游园会",
		Summary:       "集章打卡",
		Description:   "详细说明",
		Location:      "银杏大道",
		StartsAt:      starts,
		EndsAt:        ends,
		Status:        activity.StatusDraft,
		TempSchema:    fields,
		UniquePerUser: true,
		Extra:         map[string]any{"organizer": "学生会"},
		CreatedBy:     7,
	}
	if err := repo.Create(ctx, a); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a.ID <= 0 {
		t.Fatalf("Create 应回填 ID，实际 %d", a.ID)
	}

	tbl := activity.TempTableName(a.ID)
	if err := repo.EnsureTempTable(ctx, tbl, fields, true); err != nil {
		t.Fatalf("EnsureTempTable: %v", err)
	}
	if err := repo.SetTempTable(ctx, a.ID, tbl); err != nil {
		t.Fatalf("SetTempTable: %v", err)
	}
	if checkTableExists != nil && !checkTableExists(t, tbl) {
		t.Fatalf("动态物理表 %s 应已存在", tbl)
	}

	if err := repo.SetCoverKey(ctx, a.ID, "activities/1/cover/abc.png"); err != nil {
		t.Fatalf("SetCoverKey: %v", err)
	}
	if err := repo.SetDistPrefix(ctx, a.ID, "activities/1/dist/"); err != nil {
		t.Fatalf("SetDistPrefix: %v", err)
	}
	pubAt := fixedNow().Add(time.Minute)
	if err := repo.SetStatus(ctx, a.ID, activity.StatusPublished, &pubAt); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}

	got, err := repo.FindByID(ctx, a.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if got.TempTableName != tbl || got.Status != activity.StatusPublished || len(got.TempSchema) != len(fields) {
		t.Fatalf("FindByID 往返失真: %+v", got)
	}

	// 插入第一条记录（覆盖 6 种类型）
	signedAt := time.Date(2026, 12, 10, 11, 30, 0, 0, time.UTC)
	rec1, err := repo.InsertTempRecord(ctx, tbl, fields, 101, map[string]any{
		"student_name": "张三",
		"age":          int64(20),
		"gpa":          3.85,
		"checked":      true,
		"meta":         map[string]any{"college": "信工", "items": []any{"a", "b"}},
		"signed_at":    signedAt,
	}, fixedNow())
	if err != nil {
		t.Fatalf("InsertTempRecord #1: %v", err)
	}
	if rec1.ID != 1 {
		t.Fatalf("首条记录 ID 应为 1，实际 %d", rec1.ID)
	}

	// 同一用户重复提交 -> 23505 唯一约束映射为 CodeConflict
	if _, err := repo.InsertTempRecord(ctx, tbl, fields, 101, map[string]any{
		"student_name": "张三重复",
		"age":          int64(20),
	}, fixedNow()); err == nil {
		t.Fatal("uniquePerUser 重复插入应报错")
	} else if code, ok := apperr.CodeOf(err); !ok || code != apperr.CodeConflict {
		t.Fatalf("期望 CodeConflict，实际 code=%v ok=%v err=%v", code, ok, err)
	}

	// 第二位用户插入（可空字段留空）
	rec2, err := repo.InsertTempRecord(ctx, tbl, fields, 102, map[string]any{
		"student_name": "李四",
		"age":          int64(21),
	}, fixedNow().Add(time.Minute))
	if err != nil {
		t.Fatalf("InsertTempRecord #2: %v", err)
	}

	// 按用户查询并校验 6 种类型往返
	mine, err := repo.ListTempRecordsByUser(ctx, tbl, fields, 101, 10)
	if err != nil {
		t.Fatalf("ListTempRecordsByUser: %v", err)
	}
	if len(mine) != 1 || mine[0].Data["student_name"] != "张三" || mine[0].Data["age"] != int64(20) || mine[0].Data["checked"] != true {
		t.Fatalf("ListTempRecordsByUser 数据失真: %+v", mine)
	}
	if ts, ok := mine[0].Data["signed_at"].(time.Time); !ok || !ts.Equal(signedAt) {
		t.Fatalf("timestamp 往返失真: %T(%v)", mine[0].Data["signed_at"], mine[0].Data["signed_at"])
	}

	// 管理端倒序翻页（afterID）
	page1, err := repo.ListTempRecords(ctx, tbl, fields, 0, 1)
	if err != nil || len(page1) != 1 || page1[0].ID != rec2.ID {
		t.Fatalf("ListTempRecords page1 异常: len=%d err=%v", len(page1), err)
	}
	page2, err := repo.ListTempRecords(ctx, tbl, fields, page1[0].ID, 1)
	if err != nil || len(page2) != 1 || page2[0].ID != rec1.ID {
		t.Fatalf("ListTempRecords page2 异常: len=%d err=%v", len(page2), err)
	}

	// 统计
	st, err := repo.TempRecordStats(ctx, tbl)
	if err != nil {
		t.Fatalf("TempRecordStats: %v", err)
	}
	if st.Total != 2 || st.UniqueUsers != 2 {
		t.Fatalf("Stats 不符: %+v", st)
	}

	// TRUNCATE RESTART IDENTITY
	if err := repo.TruncateTempTable(ctx, tbl); err != nil {
		t.Fatalf("TruncateTempTable: %v", err)
	}
	stAfter, err := repo.TempRecordStats(ctx, tbl)
	if err != nil || stAfter.Total != 0 || stAfter.UniqueUsers != 0 {
		t.Fatalf("Truncate 后统计应归零: %+v err=%v", stAfter, err)
	}
	recAfterTrunc, err := repo.InsertTempRecord(ctx, tbl, fields, 101, map[string]any{
		"student_name": "重置后",
		"age":          int64(19),
	}, fixedNow())
	if err != nil || recAfterTrunc.ID != 1 {
		t.Fatalf("TRUNCATE RESTART IDENTITY 后新记录 ID 应重归 1，实际 %+v err=%v", recAfterTrunc, err)
	}

	// DROP TABLE
	if err := repo.DropTempTable(ctx, tbl); err != nil {
		t.Fatalf("DropTempTable: %v", err)
	}
	if checkTableExists != nil && checkTableExists(t, tbl) {
		t.Fatalf("DROP TABLE 后物理表 %s 不应再存在", tbl)
	}

	// 软删后 FindByID 返回 NotFound，重复 MarkDeleted 幂等
	if err := repo.MarkDeleted(ctx, a.ID, fixedNow().Add(time.Hour)); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}
	if err := repo.MarkDeleted(ctx, a.ID, fixedNow().Add(2*time.Hour)); err != nil {
		t.Fatalf("MarkDeleted 应幂等: %v", err)
	}
	if _, err := repo.FindByID(ctx, a.ID); err == nil {
		t.Fatal("软删后 FindByID 应返回 NotFound")
	}
}

func TestActivityMemoryRepo_Contract(t *testing.T) {
	repo := store.NewActivityMemoryRepo(fixedNow)
	runRepoContract(t, repo, func(t *testing.T, tableName string) bool {
		return repo.HasTempTable(tableName)
	})
}

// ---------- Postgres 真实集成测试 ----------

func newPGTestPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("未设置 DATABASE_URL，跳过 Postgres 集成测试")
		return nil, ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Skipf("Postgres 连接池创建失败，跳过：%v", err)
		return nil, ""
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Skipf("Postgres 不可达，跳过：%v", err)
		return nil, ""
	}

	schema := testSchemaName(t)
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+quoteTestIdent(schema)+" CASCADE"); err != nil {
		admin.Close()
		t.Fatalf("清理旧 schema %s 失败：%v", schema, err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoteTestIdent(schema)); err != nil {
		admin.Close()
		t.Fatalf("建 schema %s 失败：%v", schema, err)
	}

	isolated, err := pg.WithSearchPath(base, schema)
	if err != nil {
		admin.Close()
		t.Fatalf("拼隔离 DSN 失败：%v", err)
	}
	if err := pg.Migrate(ctx, isolated); err != nil {
		admin.Close()
		t.Fatalf("迁移失败：%v", err)
	}

	pool, err := pgxpool.New(ctx, isolated)
	if err != nil {
		admin.Close()
		t.Fatalf("建业务连接池失败：%v", err)
	}

	t.Cleanup(func() {
		pool.Close()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+quoteTestIdent(schema)+" CASCADE")
		admin.Close()
	})
	return pool, schema
}

func testSchemaName(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	for _, r := range strings.ToLower(t.Name()) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	name := "t_act_" + sb.String()
	if len(name) > 40 {
		name = name[:40]
	}
	return fmt.Sprintf("%s_%d", name, activitySchemaSeq.Add(1))
}

func quoteTestIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func TestActivityPGRepo_ContractAndDynamicTable(t *testing.T) {
	pool, schema := newPGTestPool(t)
	if pool == nil {
		return
	}
	repo := store.NewActivityPGRepo(pool, fixedNow)

	checkExists := func(t *testing.T, tableName string) bool {
		t.Helper()
		var exists bool
		err := pool.QueryRow(context.Background(), `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				 WHERE table_schema = $1 AND table_name = $2
			)`, schema, tableName).Scan(&exists)
		if err != nil {
			t.Fatalf("查询 information_schema 失败: %v", err)
		}
		return exists
	}

	runRepoContract(t, repo, checkExists)
}

func TestActivityPGRepo_NonUniqueIndexAndCursorPaging(t *testing.T) {
	pool, _ := newPGTestPool(t)
	if pool == nil {
		return
	}
	ctx := context.Background()
	repo := store.NewActivityPGRepo(pool, fixedNow)

	// 验证 uniquePerUser=false 时同用户可多次提交，且 ListPublished 游标翻页不重不漏
	base := fixedNow()
	var ids []int64
	for i := 0; i < 3; i++ {
		pub := base.Add(time.Duration(i) * time.Minute)
		a := &activity.Activity{
			Title:         fmt.Sprintf("活动-%d", i),
			StartsAt:      base.Add(time.Duration(i) * time.Hour),
			EndsAt:        base.Add(time.Duration(i+5) * time.Hour),
			Status:        activity.StatusPublished,
			PublishedAt:   &pub,
			UniquePerUser: false,
			TempSchema:    []activity.FieldSpec{{Name: "note", Type: activity.FieldText}},
		}
		if err := repo.Create(ctx, a); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		ids = append(ids, a.ID)
	}

	// 对第一条建非唯一临时表并允许同用户提交两次
	tbl := activity.TempTableName(ids[0])
	fields := []activity.FieldSpec{{Name: "note", Type: activity.FieldText}}
	if err := repo.EnsureTempTable(ctx, tbl, fields, false); err != nil {
		t.Fatalf("EnsureTempTable(non-unique): %v", err)
	}
	if _, err := repo.InsertTempRecord(ctx, tbl, fields, 200, map[string]any{"note": "first"}, base); err != nil {
		t.Fatalf("Insert #1: %v", err)
	}
	if _, err := repo.InsertTempRecord(ctx, tbl, fields, 200, map[string]any{"note": "second"}, base.Add(time.Second)); err != nil {
		t.Fatalf("Insert #2 (non-unique should succeed): %v", err)
	}
	st, err := repo.TempRecordStats(ctx, tbl)
	if err != nil || st.Total != 2 || st.UniqueUsers != 1 {
		t.Fatalf("非唯一表统计应为 total=2 uniqueUsers=1，实际 %+v err=%v", st, err)
	}

	// 游标翻页（limit=1）逐页取完应严格按 starts_at DESC 返回 ids[2], ids[1], ids[0]
	var paged []int64
	var cur activity.PageCursor
	for i := 0; i < 5; i++ {
		page, err := repo.ListPublished(ctx, cur, 1)
		if err != nil {
			t.Fatalf("ListPublished: %v", err)
		}
		if len(page) == 0 {
			break
		}
		paged = append(paged, page[0].ID)
		cur = activity.PageCursor{Time: page[0].StartsAt, ID: page[0].ID}
	}
	want := []int64{ids[2], ids[1], ids[0]}
	if fmt.Sprint(paged) != fmt.Sprint(want) {
		t.Fatalf("ListPublished 游标翻页顺序不符: got %v want %v", paged, want)
	}
}
