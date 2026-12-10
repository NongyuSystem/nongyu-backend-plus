package store_test

// PG 契约测试：用同一套场景跑内存与 PG 两个实现并逐项比对。
//
// 为什么必须做：排序三元组、游标条件、过期过滤、LIKE 转义这几处
// 在内存实现和 SQL 里是两套写法，任何一处语义不同都会让线上表现与测试不符。
//
// 无 DATABASE_URL 时自动 skip。

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content"
	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/content/feed/store"
	"nongyu-backend-plus/internal/platform/pg"
	"nongyu-backend-plus/migrations"
)

const testSchemaName = "nongyu-backend-plus/internal/content/feed"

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

// newPGService 连库、建表并返回 PG 实现。
func newPGService(t *testing.T) *feed.Service {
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

	if err := applyFeedSchema(ctx, pool); err != nil {
		t.Fatalf("建表失败：%v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE feed_items RESTART IDENTITY`); err != nil {
		t.Fatalf("清表失败：%v", err)
	}

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo, err := store.NewFeedPGRepo(ctx, pool, func() time.Time { return base })
	if err != nil {
		t.Fatalf("构造仓储失败：%v", err)
	}
	return feed.New(repo).WithClock(func() time.Time { return base })
}

// applyFeedSchema 用迁移文件建表。
//
// 走 embed 的 migrations.Files() 而不是相对路径读文件：
// 相对路径随 go test 工作目录变化，且 embed 里的就是生产执行的那份 SQL。
func applyFeedSchema(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := migrations.Files()
	if err != nil {
		return err
	}
	for _, f := range files {
		need := strings.Contains(f.Name, "feed") ||
			f.Name == "0002_identity.sql" ||
			f.Name == "0005_content.sql" ||
			f.Name == "0027_content_ranking.sql"
		if !need {
			continue
		}
		if _, err := pool.Exec(ctx, f.SQL); err != nil {
			// 迁移里有 DO $$ ... $$ 包住的扩展创建，pg_trgm 不可用时会 NOTICE 而非报错。
			// 但其它错误要暴露出来。
			if strings.Contains(err.Error(), "pg_trgm") {
				continue
			}
			return err
		}
	}
	return nil
}

// TestPGLayerOrder 验证 PG 侧的分层排序与内存实现一致。
//
// 这条专门盯 layerExpr 那个 CASE：它是 SQL 里唯一一处「领域规则写在字符串里」，
// 最容易与 Go 侧的 feed.LayerOf 漂移。
func TestPGLayerOrder(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 置顶（最旧，但必须第一）
	pinned, _ := feed.FromAnnouncement(1, "置顶通知", "", true, base.Add(-100*time.Hour), nil)
	if err := svc.Upsert(ctx, pinned); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 活跃二课帖（10 分钟后截止）
	in10 := base.Add(10 * time.Minute)
	hot, _ := feed.BuildItem(feed.SourceInput{
		SourceType: feed.SourceSecondclassPost, SourceID: 2, Title: "即将截止",
		PublishedAt: base.Add(-1 * time.Hour), SignupEndAt: &in10,
	})
	if err := svc.Upsert(ctx, hot); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 普通帖子
	normal, _ := feed.FromPost(3, "普通帖子", "", "", "", base.Add(-1*time.Hour))
	if err := svc.Upsert(ctx, normal); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 已截止（1 小时前，仍在 24 小时内保留期）
	over := base.Add(-1 * time.Hour)
	cold, _ := feed.BuildItem(feed.SourceInput{
		SourceType: feed.SourceSecondclassPost, SourceID: 4, Title: "已截止",
		PublishedAt: base.Add(-1 * time.Hour), SignupEndAt: &over,
	})
	if err := svc.Upsert(ctx, cold); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	page, err := svc.List(ctx, feed.Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("应有 4 条，实际 %d", len(page.Items))
	}

	want := []string{"置顶通知", "即将截止", "普通帖子", "已截止"}
	got := make([]string, len(page.Items))
	for i, it := range page.Items {
		got[i] = it.Title
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("PG 层序应为 %v，实际 %v", want, got)
		}
	}
}

// TestPGHidesOldExpiredWithoutKeyword 验证 PG 侧「无搜索隐藏过期、有搜索保留」。
func TestPGHidesOldExpiredWithoutKeyword(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	old := base.Add(-25 * time.Hour)
	it, _ := feed.BuildItem(feed.SourceInput{
		SourceType: feed.SourceSecondclassPost, SourceID: 1, Title: "太老的二课帖",
		PublishedAt: base.Add(-26 * time.Hour), SignupEndAt: &old,
	})
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	// 无搜索：隐藏
	page, err := svc.List(ctx, feed.Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("无搜索时应隐藏过期二课帖，实际 %d 条", len(page.Items))
	}

	// 有搜索：保留
	page2, err := svc.List(ctx, feed.Query{Keyword: "太老"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(page2.Items) != 1 {
		t.Fatalf("有搜索时应保留，实际 %d 条", len(page2.Items))
	}
}

// TestPGLayerCursorPagination 验证 PG 侧跨层翻页不重不漏。
func TestPGLayerCursorPagination(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 三个层各 3 条
	for i := 0; i < 3; i++ {
		at := base.Add(-time.Duration(i) * time.Minute)
		it, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourcePost, SourceID: int64(i + 1),
			Title: "普通", PublishedAt: at,
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	for i := 0; i < 3; i++ {
		signup := base.Add(time.Duration(10+i) * time.Minute)
		at := base.Add(-time.Duration(i) * time.Minute)
		it, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourceSecondclassPost, SourceID: int64(100 + i),
			Title: "活跃", PublishedAt: at, SignupEndAt: &signup,
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	for i := 0; i < 3; i++ {
		over := base.Add(-time.Duration(1+i) * time.Hour)
		at := base.Add(-time.Duration(i) * time.Minute)
		it, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourceSecondclassPost, SourceID: int64(200 + i),
			Title: "已截止", PublishedAt: at, SignupEndAt: &over,
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	seen := map[int64]bool{}
	cursor := ""
	pages := 0
	for {
		page, err := svc.List(ctx, feed.Query{}, cursor, 4)
		if err != nil {
			t.Fatalf("List 失败：%v", err)
		}
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Fatalf("ID=%d 在 PG 侧翻页中重复", it.ID)
			}
			seen[it.ID] = true
		}
		pages++
		if !page.HasMore {
			break
		}
		cursor = feed.EncodeCursor(page.Next)
		if pages > 10 {
			t.Fatal("翻页次数异常")
		}
	}
	if len(seen) != 9 {
		t.Fatalf("应遍历 9 条，实际 %d（PG 侧跨层漏条）", len(seen))
	}
}

// TestPGAndMemoryAgree 用同一套场景跑两个实现，逐条比对结果。
func TestPGAndMemoryAgree(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 构造场景：混合来源、不同时间、置顶、过期
	build := func(svc *feed.Service) {
		ctx := context.Background()
		mustUpsert := func(it *feed.Item, err error) {
			if err != nil {
				t.Fatalf("构造失败：%v", err)
			}
			if err := svc.Upsert(ctx, it); err != nil {
				t.Fatalf("写入失败：%v", err)
			}
		}

		p1, e1 := feed.FromPost(1, "帖子篮球赛", "正文", "", "作者A", base.Add(-1*time.Hour))
		mustUpsert(p1, e1)
		p2, e2 := feed.FromPost(2, "帖子讲座", "量子计算", "", "作者B", base.Add(-3*time.Hour))
		mustUpsert(p2, e2)

		past := base.Add(-30 * time.Minute)
		a1, e3 := feed.FromAnnouncement(1, "置顶通知", "重要", true, base.Add(-48*time.Hour), nil)
		mustUpsert(a1, e3)
		a2, e4 := feed.FromAnnouncement(2, "过期通知", "旧", false, base.Add(-2*time.Hour), &past)
		mustUpsert(a2, e4)

		s1, e5 := feed.FromSecondclassPost(1, "二课篮球", "活动", "", base.Add(-2*time.Hour), "")
		mustUpsert(s1, e5)
	}

	memRepo := feed.NewMemoryRepo().WithClock(func() time.Time { return base })
	memSvc := feed.New(memRepo).WithClock(func() time.Time { return base })
	pgSvc := newPGService(t)

	build(memSvc)
	build(pgSvc)

	ctx := context.Background()

	cases := []struct {
		name string
		q    feed.Query
	}{
		{"全部", feed.Query{}},
		{"只看帖子", feed.Query{Source: feed.SourcePost}},
		{"只看通知", feed.Query{Source: feed.SourceAnnouncement}},
		{"搜索篮球", feed.Query{Keyword: "篮球"}},
		{"搜索量子", feed.Query{Keyword: "量子"}},
		{"帖子里搜篮球", feed.Query{Source: feed.SourcePost, Keyword: "篮球"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memPage, err := memSvc.List(ctx, tc.q, "", 10)
			if err != nil {
				t.Fatalf("内存实现失败：%v", err)
			}
			pgPage, err := pgSvc.List(ctx, tc.q, "", 10)
			if err != nil {
				t.Fatalf("PG 实现失败：%v", err)
			}

			if len(memPage.Items) != len(pgPage.Items) {
				t.Fatalf("条数不一致：memory=%d pg=%d", len(memPage.Items), len(pgPage.Items))
			}
			for i := range memPage.Items {
				m, p := memPage.Items[i], pgPage.Items[i]
				if m.SourceType != p.SourceType || m.SourceID != p.SourceID {
					t.Fatalf("第 %d 条来源不一致：memory=%s/%d pg=%s/%d",
						i, m.SourceType, m.SourceID, p.SourceType, p.SourceID)
				}
				if !m.FeedAt.Equal(p.FeedAt) {
					t.Fatalf("第 %d 条 feed_at 不一致：memory=%s pg=%s",
						i, m.FeedAt, p.FeedAt)
				}
				if m.Pinned != p.Pinned {
					t.Fatalf("第 %d 条 pinned 不一致", i)
				}
			}
		})
	}
}

// TestPGSortsByTriple 验证 PG 的排序与内存实现一致（置顶优先）。
func TestPGSortsByTriple(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 普通较新
	a, _ := feed.FromPost(1, "普通较新", "", "", "", base.Add(-1*time.Hour))
	if err := svc.Upsert(ctx, a); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 置顶最旧
	b, _ := feed.FromAnnouncement(1, "置顶最旧", "", true, base.Add(-72*time.Hour), nil)
	if err := svc.Upsert(ctx, b); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	page, err := svc.List(ctx, feed.Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(page.Items))
	}
	if page.Items[0].Title != "置顶最旧" {
		t.Fatalf("PG 侧置顶应排第一，实际 %q", page.Items[0].Title)
	}
}

// TestPGCursorPagination 验证 PG 游标翻页不重不漏。
func TestPGCursorPagination(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 15; i++ {
		it, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourcePost, SourceID: int64(i + 1), Title: "内容",
			PublishedAt: base.Add(-time.Duration(i) * time.Minute),
		})
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	seen := map[int64]bool{}
	cursor := ""
	for {
		page, err := svc.List(ctx, feed.Query{}, cursor, 4)
		if err != nil {
			t.Fatalf("List 失败：%v", err)
		}
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Fatalf("ID=%d 重复出现", it.ID)
			}
			seen[it.ID] = true
		}
		if !page.HasMore {
			break
		}
		cursor = feed.EncodeCursor(page.Next)
	}
	if len(seen) != 15 {
		t.Fatalf("应遍历到 15 条，实际 %d（Pg 游标漏条）", len(seen))
	}
}

// TestPGExpiredHidden 验证 PG 侧过期过滤。
func TestPGExpiredHidden(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	past := base.Add(-time.Hour)
	it, _ := feed.BuildItem(feed.SourceInput{
		SourceType: feed.SourceAnnouncement, SourceID: 1, Title: "已过期",
		PublishedAt: base.Add(-2 * time.Hour), ExpiresAt: &past,
	})
	if err := svc.Upsert(ctx, it); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	page, err := svc.List(ctx, feed.Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("PG 侧过期内容不该出现，实际 %d 条", len(page.Items))
	}
}

// TestPGUpsertIdempotent 验证 PG 的幂等写入。
func TestPGUpsertIdempotent(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 3; i++ {
		it, _ := feed.FromPost(99, "同一篇", "正文", "", "作者", base)
		if err := svc.Upsert(ctx, it); err != nil {
			t.Fatalf("第 %d 次写入失败：%v", i+1, err)
		}
	}
	page, _ := svc.List(ctx, feed.Query{}, "", 10)
	if len(page.Items) != 1 {
		t.Fatalf("同源重复写入应只有 1 条，实际 %d", len(page.Items))
	}
}

// TestPGLIKEWildcardEscaped 验证搜索里的通配符被转义。
//
// 不转义的后果：用户搜 "50%" 会变成通配模式，结果莫名其妙。
func TestPGLIKEWildcardEscaped(t *testing.T) {
	svc := newPGService(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	a, _ := feed.FromPost(1, "打五折 50%", "", "", "", base)
	if err := svc.Upsert(ctx, a); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	b, _ := feed.FromPost(2, "完全无关的标题", "", "", "", base)
	if err := svc.Upsert(ctx, b); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	// 搜 "50%" 应只命中第一条，而不是把 % 当通配符命中全部
	page, err := svc.List(ctx, feed.Query{Keyword: "50%"}, "", 10)
	if err != nil {
		t.Fatalf("搜索失败：%v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("「50%%」应只命中 1 条，实际 %d（通配符未转义）", len(page.Items))
	}
}

// TestPGListHotAndMetricsContract 验证 PG 侧 ListHot、UpdateMetricsBySource、
// IncrementClick、RecomputeHotScores 与 MemoryRepo 及共用热度公式一致。
func TestPGListHotAndMetricsContract(t *testing.T) {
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

	if err := applyFeedSchema(ctx, pool); err != nil {
		t.Fatalf("建表失败：%v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE feed_items RESTART IDENTITY`); err != nil {
		t.Fatalf("清表失败：%v", err)
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	pgRepo, err := store.NewFeedPGRepo(ctx, pool, func() time.Time { return now })
	if err != nil {
		t.Fatalf("构造仓储失败：%v", err)
	}
	pgSvc := feed.New(pgRepo).WithClock(func() time.Time { return now })

	memRepo := feed.NewMemoryRepo().WithClock(func() time.Time { return now })
	memSvc := feed.New(memRepo).WithClock(func() time.Time { return now })

	seed := func(svc *feed.Service) {
		pinned, _ := feed.FromAnnouncement(1, "置顶通知", "", true, now.Add(-100*time.Hour), nil)
		if err := svc.Upsert(ctx, pinned); err != nil {
			t.Fatal(err)
		}
		in10 := now.Add(10 * time.Minute)
		urgent, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourceSecondclassPost, SourceID: 2, Title: "即将截止",
			PublishedAt: now.Add(-24 * time.Hour), SignupEndAt: &in10,
		})
		if err := svc.Upsert(ctx, urgent); err != nil {
			t.Fatal(err)
		}
		pOldHot, _ := feed.FromPost(10, "旧热帖", "", "", "", now.Add(-5*time.Hour))
		if err := svc.Upsert(ctx, pOldHot); err != nil {
			t.Fatal(err)
		}
		if err := svc.SyncMetrics(ctx, feed.SourcePost, 10, content.Metrics{
			Clicks: 20, Likes: 8, Replies: 4, Favorites: 6,
		}); err != nil {
			t.Fatal(err)
		}
		pNewCold, _ := feed.FromPost(11, "新冷帖", "", "", "", now.Add(-10*time.Minute))
		if err := svc.Upsert(ctx, pNewCold); err != nil {
			t.Fatal(err)
		}
		over := now.Add(-1 * time.Hour)
		cold, _ := feed.BuildItem(feed.SourceInput{
			SourceType: feed.SourceSecondclassPost, SourceID: 3, Title: "已截止",
			PublishedAt: now.Add(-2 * time.Hour), SignupEndAt: &over,
		})
		if err := svc.Upsert(ctx, cold); err != nil {
			t.Fatal(err)
		}
	}

	seed(memSvc)
	seed(pgSvc)

	// 1. 逐页比对 ListHot（每页 2 条）
	var memTitles, pgTitles []string
	for cur := ""; ; {
		p, err := memSvc.ListHot(ctx, feed.Query{}, cur, 2)
		if err != nil {
			t.Fatalf("memory ListHot 失败：%v", err)
		}
		for _, it := range p.Items {
			memTitles = append(memTitles, it.Title)
		}
		if !p.HasMore {
			break
		}
		cur = feed.EncodeHotCursor(p.Next)
	}
	for cur := ""; ; {
		p, err := pgSvc.ListHot(ctx, feed.Query{}, cur, 2)
		if err != nil {
			t.Fatalf("pg ListHot 失败：%v", err)
		}
		for _, it := range p.Items {
			pgTitles = append(pgTitles, it.Title)
		}
		if !p.HasMore {
			break
		}
		cur = feed.EncodeHotCursor(p.Next)
	}
	want := []string{"置顶通知", "即将截止", "旧热帖", "新冷帖", "已截止"}
	if len(pgTitles) != len(want) || len(memTitles) != len(want) {
		t.Fatalf("条数不符：want=%v mem=%v pg=%v", want, memTitles, pgTitles)
	}
	for i := range want {
		if pgTitles[i] != want[i] || memTitles[i] != want[i] {
			t.Fatalf("顺序不符：want=%v mem=%v pg=%v", want, memTitles, pgTitles)
		}
	}

	// 2. 验证 IncrementClick 与 Go 公式一致
	pgOldHot, err := pgRepo.FindBySource(ctx, feed.SourcePost, 10)
	if err != nil {
		t.Fatalf("FindBySource 失败：%v", err)
	}
	updated, err := pgRepo.IncrementClick(ctx, pgOldHot.ID, now)
	if err != nil {
		t.Fatalf("IncrementClick 失败：%v", err)
	}
	if updated.ClickCount != 21 {
		t.Fatalf("click_count 应为 21，实际 %d", updated.ClickCount)
	}
	wantScore := content.HotScore(
		content.Metrics{Clicks: 21, Likes: 8, Replies: 4, Favorites: 6},
		5*time.Hour,
		feed.SourcePrior(feed.SourcePost),
	)
	if math.Abs(updated.HotScore-wantScore) > 1e-9 {
		t.Fatalf("PG IncrementClick hot_score 不符：got=%.12f want=%.12f", updated.HotScore, wantScore)
	}

	// 3. 验证 RecomputeHotScores 窗口过滤与衰减
	later := now.Add(24 * time.Hour)
	n, err := pgRepo.RecomputeHotScores(ctx, later, 30*time.Hour)
	if err != nil {
		t.Fatalf("RecomputeHotScores 失败：%v", err)
	}
	// later-30h = now-6h：pinned(now-100h) 与 urgent(now-24h) 在窗口外，
	// 其余 3 条（now-5h, now-10m, now-2h）在窗口内
	if n != 3 {
		t.Fatalf("窗口内应重算 3 条，实际 %d", n)
	}
	afterRecompute, err := pgRepo.FindByID(ctx, pgOldHot.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantLater := content.HotScore(
		content.Metrics{Clicks: 21, Likes: 8, Replies: 4, Favorites: 6},
		29*time.Hour,
		feed.SourcePrior(feed.SourcePost),
	)
	if math.Abs(afterRecompute.HotScore-wantLater) > 1e-9 {
		t.Fatalf("PG RecomputeHotScores hot_score 不符：got=%.12f want=%.12f", afterRecompute.HotScore, wantLater)
	}
}
