package store_test

// PG 集成测试公共设施（原属已删除的 internal/platform/pgstore，按域拆分后各包自带一份）。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/platform/pg"
)

// schemaSeq 保证同一次运行里的 schema 名互不重复。
var schemaSeq atomic.Int64

// newPGTestPool 为本测试建一个独立 schema、跑完全部迁移，返回指向它的连接池。
//
// 返回 nil 表示环境没有配置 DATABASE_URL（此时测试已被 Skip，调用方直接 return）。
func newPGTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("未设置 DATABASE_URL，跳过 Postgres 集成测试")
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Skipf("Postgres 连接池创建失败，跳过：%v", err)
		return nil
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Skipf("Postgres 不可达，跳过：%v", err)
		return nil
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
	return pool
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
	name := "t_store_" + sb.String()
	if len(name) > 40 {
		name = name[:40]
	}
	return fmt.Sprintf("%s_%d", name, schemaSeq.Add(1))
}

func quoteTestIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func fixedNow() time.Time {
	return time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
}
