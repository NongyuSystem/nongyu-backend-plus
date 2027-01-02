package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/platform/pg"
	"nongyu-backend-plus/internal/school/jiaowu"
	"nongyu-backend-plus/internal/school/jiaowu/store"
)

func TestPGCatalogLifecycle(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("未设置 DATABASE_URL，跳过 Postgres 开课目录集成测试")
	}
	ctx := context.Background()
	isolated, err := pg.EnsureTestSchema(ctx, dsn, "nongyu-backend-plus/internal/school/jiaowu/catalog")
	if err != nil {
		t.Fatalf("EnsureTestSchema 失败：%v", err)
	}
	if err := pg.Migrate(ctx, isolated); err != nil {
		t.Fatalf("Migrate 失败：%v", err)
	}
	pool, err := pgxpool.New(ctx, isolated)
	if err != nil {
		t.Fatalf("连接 Postgres 失败：%v", err)
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, "TRUNCATE TABLE jiaowu_course_catalog RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}

	repo := store.NewCatalogPGRepo(pool)
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

	n, err := repo.UpsertBatch(ctx, "2026-2027-1", []jiaowu.CatalogCourse{
		{CourseCode: "1001", CourseName: "高等数学", Teacher: "张%_师", Campus: "雅安", Category: "必修课", RemainingCount: 10},
		{CourseCode: "1002", CourseName: "大学物理", Teacher: "王老师", Campus: "成都", Category: "必修课", RemainingCount: 0},
	}, false, now)
	if err != nil || n != 2 {
		t.Fatalf("UpsertBatch 失败：n=%d err=%v", n, err)
	}

	// 验证 LIKE 通配符转义（搜 "%_" 只应命中张%_师，不误匹配所有行）。
	page, err := repo.Query(ctx, jiaowu.CatalogQuery{Keyword: "%_", Page: 1, Limit: 20})
	if err != nil || page.Total != 1 || page.Items[0].CourseCode != "1001" {
		t.Fatalf("LIKE 转义或查询不符：page=%+v err=%v", page, err)
	}

	meta, err := repo.Meta(ctx, "")
	if err != nil || meta.Total != 2 || len(meta.Campuses) != 2 {
		t.Fatalf("Meta 不符：meta=%+v err=%v", meta, err)
	}
}
