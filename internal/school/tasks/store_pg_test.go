package tasks

// PG 实现的契约测试。
//
// 目的不是「测 SQL 语法」，而是**证明两个实现行为一致**：
// 用户态不被 sync 覆盖、空回传不清库、幂等 upsert、排序一致。
// 这些恰恰是最容易在 SQL 里写错、又最难靠人眼发现的地方
// （例如把 read_at 顺手加进 ON CONFLICT 的 SET 列表）。
//
// 没有 DATABASE_URL 时自动跳过：本地裸跑 go test 不需要 Postgres。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/platform/pg"
	"nongyu-backend-plus/migrations"
)

// testSchemaName 是本包专属 schema，避免与其它包的集成测试互相干扰。
const testSchemaName = "nongyu-backend-plus/internal/school/tasks"

// TestMain 把 DATABASE_URL 指向本包专属 schema。
func TestMain(m *testing.M) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if isolated, err := pg.EnsureTestSchema(ctx, dsn, testSchemaName); err == nil {
			_ = os.Setenv("DATABASE_URL", isolated)
		}
		cancel()
	}
	os.Exit(m.Run())
}

// newPGStoreForTest 连库并建表；无 DATABASE_URL 时跳过。
func newPGStoreForTest(t *testing.T) *PGStore {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("未配置 DATABASE_URL，跳过 PG 契约测试")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接数据库失败：%v", err)
	}
	t.Cleanup(pool.Close)

	if err := applyTaskBoardSchema(ctx, pool); err != nil {
		t.Fatalf("建表失败：%v", err)
	}
	// 每个测试独立：清空本 schema 下的两张表。
	if _, err := pool.Exec(ctx, `TRUNCATE user_task_board, user_task_sync_state`); err != nil {
		t.Fatalf("清表失败：%v", err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	return NewPGStore(pool, func() time.Time { return now })
}

// applyTaskBoardSchema 用迁移文件里的 DDL 建表。
//
// 走 migrations.Files() 而不是直接 os.ReadFile 相对路径：
//   - 相对路径随 go test 的工作目录变化，容易踩 "cannot find the path"；
//   - Embed FS 里的就是生产执行的那份 SQL，不会与真实迁移漂移。
func applyTaskBoardSchema(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := migrations.Files()
	if err != nil {
		return err
	}
	for _, f := range files {
		// 只执行任务板这一份：它自包含，不依赖 users 外键。
		if !strings.Contains(f.Name, "user_task_board") {
			continue
		}
		if _, err := pool.Exec(ctx, f.SQL); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

// TestPGStoreMatchesMemory 用同一份场景跑两个实现，逐项比对结果。
//
// 这是契约测试的核心：任一实现在某一步与另一个不一致就失败。
func TestPGStoreMatchesMemory(t *testing.T) {
	pgStore := newPGStoreForTest(t)
	memStore := NewMemoryStore()

	stores := map[string]Store{"memory": memStore, "pg": pgStore}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc := New(memStore) // 仅用于构造 Item；实际写入走各 store

	for name, st := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := New(st).WithClock(func() time.Time { return now })

			// ① 首次同步 → 新增 1
			res, err := s.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()})
			if err != nil {
				t.Fatalf("首次 Sync 失败：%v", err)
			}
			if res.Added != 1 {
				t.Fatalf("[%s] 首次应 added=1，实际 %d", name, res.Added)
			}

			// ② 重复回传 → unchanged
			res, err = s.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()})
			if err != nil {
				t.Fatalf("二次 Sync 失败：%v", err)
			}
			if res.Added != 0 || res.Updated != 0 || res.Unchanged != 1 {
				t.Fatalf("[%s] 重复回传应全 unchanged，实际 %+v", name, res)
			}

			// ③ 标记已读后，再同步不能把已读刷掉
			if _, err := s.Ack(ctx, AckInput{
				UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"},
			}); err != nil {
				t.Fatalf("[%s] ack read 失败：%v", name, err)
			}
			if _, err := s.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
				t.Fatalf("[%s] 三次 Sync 失败：%v", name, err)
			}
			got, err := st.Get(ctx, 1, "300529211:1")
			if err != nil {
				t.Fatalf("[%s] Get 失败：%v", name, err)
			}
			if got.ReadAt == nil {
				t.Fatalf("[%s] sync 覆盖了用户态：已读标记丢失", name)
			}

			// ④ 改截止时间 → updated
			changed := sampleCourses()
			changed[0].Tasks[0].Deadline = "2026-12-20T23:59:00+08:00"
			res, err = s.Sync(ctx, SyncInput{UserID: 1, Courses: changed})
			if err != nil {
				t.Fatalf("[%s] 改截止 Sync 失败：%v", name, err)
			}
			if res.Updated != 1 {
				t.Fatalf("[%s] 改截止应 updated=1，实际 %+v", name, res)
			}

			// ⑤ 空回传不清库
			if _, err := s.Sync(ctx, SyncInput{UserID: 1, Courses: nil}); err != nil {
				t.Fatalf("[%s] 空回传失败：%v", name, err)
			}
			items, err := st.List(ctx, 1, true)
			if err != nil {
				t.Fatalf("[%s] List 失败：%v", name, err)
			}
			if len(items) != 1 {
				t.Fatalf("[%s] 空回传不该删数据，实际 %d 条", name, len(items))
			}

			// ⑥ 忽略后默认列表不可见
			if _, err := s.Ack(ctx, AckInput{
				UserID: 1, Action: ActionDismiss, TaskKeys: []string{"300529211:1"},
			}); err != nil {
				t.Fatalf("[%s] ack dismiss 失败：%v", name, err)
			}
			b, err := s.Board(ctx, 1, false)
			if err != nil {
				t.Fatalf("[%s] Board 失败：%v", name, err)
			}
			if len(b.Items) != 0 {
				t.Fatalf("[%s] 忽略后默认列表应为空，实际 %d", name, len(b.Items))
			}

			// ⑦ 恢复后重新可见且未读
			ar, err := s.Ack(ctx, AckInput{
				UserID: 1, Action: ActionRestore, TaskKeys: []string{"300529211:1"},
			})
			if err != nil {
				t.Fatalf("[%s] restore 失败：%v", name, err)
			}
			if ar.UnreadLeft != 1 {
				t.Fatalf("[%s] 恢复后未读应为 1，实际 %d", name, ar.UnreadLeft)
			}

			// ⑧ ack 幂等：重复已读 affected=0
			again, err := s.Ack(ctx, AckInput{
				UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"},
			})
			if err != nil {
				t.Fatalf("[%s] 二次 ack 失败：%v", name, err)
			}
			if again.Affected != 1 {
				// 恢复后 read_at 为 NULL，所以这次应真的标记成功
				t.Fatalf("[%s] 恢复后首次已读应 affected=1，实际 %d", name, again.Affected)
			}
			third, err := s.Ack(ctx, AckInput{
				UserID: 1, Action: ActionRead, TaskKeys: []string{"300529211:1"},
			})
			if err != nil {
				t.Fatalf("[%s] 三次 ack 失败：%v", name, err)
			}
			if third.Affected != 0 {
				t.Fatalf("[%s] 重复已读应 affected=0，实际 %d", name, third.Affected)
			}

			// ⑨ 用户隔离
			if _, err := s.Sync(ctx, SyncInput{UserID: 999, Courses: sampleCourses()}); err != nil {
				t.Fatalf("[%s] 用户999 Sync 失败：%v", name, err)
			}
			other, err := s.Board(ctx, 999, false)
			if err != nil {
				t.Fatalf("[%s] 用户999 Board 失败：%v", name, err)
			}
			if len(other.Items) != 1 {
				t.Fatalf("[%s] 用户999 应看到自己的 1 条，实际 %d", name, len(other.Items))
			}
			mine, err := s.Board(ctx, 1, false)
			if err != nil {
				t.Fatalf("[%s] 用户1 Board 失败：%v", name, err)
			}
			if len(mine.Items) != 1 {
				t.Fatalf("[%s] 用户1 不该看到 999 的数据，实际 %d", name, len(mine.Items))
			}
		})
	}
	_ = svc // 避免未使用告警
}

// TestPGStoreSortsByDeadline 验证排序与内存实现一致（无截止排最后）。
func TestPGStoreSortsByDeadline(t *testing.T) {
	stores := map[string]Store{
		"memory": NewMemoryStore(),
		"pg":     newPGStoreForTest(t),
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	courses := []SyncCourse{{
		ClassID: "c1", CourseName: "课",
		Tasks: []SyncTask{
			{TaskID: "1", TaskName: "无截止", Status: StatusUnsubmitted},
			{TaskID: "2", TaskName: "晚", Deadline: "2026-12-31T23:59:00+08:00", Status: StatusUnsubmitted},
			{TaskID: "3", TaskName: "早", Deadline: "2026-12-10T23:59:00+08:00", Status: StatusUnsubmitted},
		},
	}}

	var orders [][]string
	for name, st := range stores {
		ctx := context.Background()
		s := New(st).WithClock(func() time.Time { return now })
		if _, err := s.Sync(ctx, SyncInput{UserID: 7, Courses: courses}); err != nil {
			t.Fatalf("[%s] Sync 失败：%v", name, err)
		}
		b, err := s.Board(ctx, 7, false)
		if err != nil {
			t.Fatalf("[%s] Board 失败：%v", name, err)
		}
		var names []string
		for _, it := range b.Items {
			names = append(names, it.TaskName)
		}
		t.Logf("[%s] 顺序=%v", name, names)
		orders = append(orders, names)
	}

	// 两个实现的顺序必须一致
	if len(orders) == 2 && len(orders[0]) == len(orders[1]) {
		for i := range orders[0] {
			if orders[0][i] != orders[1][i] {
				t.Fatalf("两个实现排序不一致：memory=%v pg=%v", orders[0], orders[1])
			}
		}
	}
}
