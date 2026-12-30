// Package store_test 是 PG 仓储的外部测试包（只用导出 API）。
//
// 隔离方案：每个测试文件用自己的 schema（CREATE SCHEMA + SET search_path），
// 跑前在该 schema 里执行权威迁移建表。这样：
//   - 与其它包（identity / platform / server 等）的集成测试并行安全；
//   - 每个测试可以从空表开始，不必靠「清理行」维持干净状态。
//
// 未设置 DATABASE_URL 时全部 t.Skip：纯单测环境（CI 无 PG）不依赖数据库。
package store_test

import (
	"context"
	"nongyu-backend-plus/internal/content/post/store"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/platform/pg"
)

// pgTestBaseTime / pgTestClock 原本与 track_pg_test.go 同处一个 pgstore 包时共享；
// 按域拆成独立 store/ 包后，本包自带一份。
// 按域拆成独立 store/ 包后，本包自带一份。
var pgTestBaseTime = time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)

func pgTestClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

// pgTestSchemaPrefix 是测试 schema 的公共前缀，便于一次性清理。
const pgTestSchemaPrefix = "t_store_"

// newPostTrackPool 建一个指向**独立 schema** 的连接池，并在其中执行全部迁移建表。
//
// schema 名由测试名派生：同一个包反复跑、或两个测试并行跑，
// 都不会互相看到对方的行。测试结束 DROP SCHEMA CASCADE。
//
// 名字带 PostTrack 前缀而不是通用的 newPGTestPool：外部测试包里
// announcement_pg_test.go 已有一个同签名的 newPGTestPool（它只建公告/消息域需要的东西），
// 两个同包同签名的函数会直接 redeclared。各自按域命名，互不干扰。
func newPostTrackPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("未设置 DATABASE_URL，跳过 Postgres 集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 管理连接：不带 search_path，用来建/删 schema。
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Skipf("Postgres 不可达，跳过：%v", err)
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Skipf("Postgres 不可达，跳过：%v", err)
	}

	schema := pgTestSchemaPrefix + pgTestSchemaName(t.Name())
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgTestQuoteIdent(schema)+" CASCADE"); err != nil {
		admin.Close()
		t.Fatalf("清理旧 schema %s：%v", schema, err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgTestQuoteIdent(schema)); err != nil {
		admin.Close()
		t.Fatalf("建 schema %s：%v", schema, err)
	}

	// 在隔离 schema 上跑权威迁移（migrations/*.sql），不手写 DDL：
	// 表结构与生产同源，测试才能发现「仓储假设了列不存在」这类问题。
	migDSN, err := pg.WithSearchPath(base, schema)
	if err != nil {
		admin.Close()
		t.Fatalf("拼迁移 DSN：%v", err)
	}
	if err := pg.Migrate(ctx, migDSN); err != nil {
		admin.Close()
		t.Fatalf("在 schema %s 上执行迁移：%v", schema, err)
	}

	pool, err := pgxpool.New(ctx, migDSN)
	if err != nil {
		admin.Close()
		t.Fatalf("建测试连接池：%v", err)
	}

	t.Cleanup(func() {
		pool.Close()
		c, cc := context.WithTimeout(context.Background(), 15*time.Second)
		defer cc()
		_, _ = admin.Exec(c, "DROP SCHEMA IF EXISTS "+pgTestQuoteIdent(schema)+" CASCADE")
		admin.Close()
	})
	return pool
}

// sanitizeSchemaName 把 t.Name() 变成合法 schema 片段。
//
// Postgres 标识符上限 63，前缀已占 10；这里截到 40 并只留 [a-z0-9_]。
func pgTestSchemaName(name string) string {
	lower := strings.ToLower(name)
	var b strings.Builder
	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	s := b.String()
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// quoteIdent 给标识符加引号（schema 名由测试名派生，理论上安全，仍显式引用）。
func pgTestQuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// ---- 帖子域测试 ----

// TestPostPGRepo_SoftDeleteAndListFilter 验收：
//   - 软删的帖子不出现在 List / ListAll；
//   - List 按板块过滤，ListAll 跨板块；
//   - FindByID 仍能取到已软删行（归属判定需要）。
func TestPostPGRepo_SoftDeleteAndListFilter(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	// 三个板块组合：反馈 2 条、留言 1 条。
	a := mustPgPost(t, repo, post.BoardFeedback, "反馈甲", 1)
	b := mustPgPost(t, repo, post.BoardFeedback, "反馈乙", 2)
	c := mustPgPost(t, repo, post.BoardCourtyard, "留言甲", 3)

	// 软删一条反馈。
	if err := repo.MarkDeleted(ctx, b.ID, pgTestBaseTime.Add(time.Minute)); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}
	// 幂等：再删一次仍返回 nil。
	if err := repo.MarkDeleted(ctx, b.ID, pgTestBaseTime.Add(2*time.Minute)); err != nil {
		t.Fatalf("重复 MarkDeleted 应幂等成功，实际 %v", err)
	}

	feedback, err := repo.List(ctx, post.BoardFeedback, post.PageCursor{}, 0)
	if err != nil {
		t.Fatalf("List(feedback): %v", err)
	}
	if len(feedback) != 1 || feedback[0].ID != a.ID {
		t.Fatalf("反馈板块应只剩未删的 %d，实际 %v", a.ID, pgPostIDs(feedback))
	}

	courtyard, err := repo.List(ctx, post.BoardCourtyard, post.PageCursor{}, 0)
	if err != nil {
		t.Fatalf("List(courtyard): %v", err)
	}
	if len(courtyard) != 1 || courtyard[0].ID != c.ID {
		t.Fatalf("留言板块应只有 %d，实际 %v", c.ID, pgPostIDs(courtyard))
	}

	all, err := repo.ListAll(ctx, post.PageCursor{}, 0, "")
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListAll 应有 2 条未删帖，实际 %v", pgPostIDs(all))
	}

	// 已软删的行仍可按 ID 取到：服务层要用它判归属与「是否已删」。
	got, err := repo.FindByID(ctx, b.ID)
	if err != nil {
		t.Fatalf("FindByID(已软删): %v", err)
	}
	if got.DeletedAt == nil {
		t.Fatalf("FindByID 应带回 deletedAt，实际 nil")
	}

	// 不存在的 ID → not_found。
	if _, err := repo.FindByID(ctx, 99999999); err == nil {
		t.Fatalf("不存在的帖子应返回错误")
	}

	// 已软删的帖子不能再被 Update（软删后编辑是用户不可见的状态）。
	if err := repo.Update(ctx, &post.Post{ID: b.ID, Title: "改", Body: "改"}); err == nil {
		t.Fatalf("已软删帖子 Update 应失败")
	}
}

// TestPostPGRepo_CursorNoDuplicate 验收游标翻页：逐页取完不重不漏。
//
// 关键点是**同刻多条**：published_at 全相同，只靠 published_at 比较会跳过/重复，
// 必须靠 (published_at, id) 行值比较兜底。
func TestPostPGRepo_CursorNoDuplicate(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	const total = 7
	// 全部用**同一个** publishedAt：最容易暴露游标只比时间不比 id 的 bug。
	for i := 0; i < total; i++ {
		mustPgPostAt(t, repo, post.BoardFeedback, "同刻帖", int64(i+1), pgTestBaseTime)
	}

	seen := map[int64]bool{}
	cur := post.PageCursor{}
	for page := 0; page < total+2; page++ {
		got, err := repo.List(ctx, post.BoardFeedback, cur, 2)
		if err != nil {
			t.Fatalf("第 %d 页 List: %v", page, err)
		}
		if len(got) == 0 {
			break
		}
		for _, p := range got {
			if seen[p.ID] {
				t.Fatalf("游标翻页出现重复 id=%d（第 %d 页）", p.ID, page)
			}
			seen[p.ID] = true
		}
		last := got[len(got)-1]
		cur = post.PageCursor{PublishedAt: last.PublishedAt, ID: last.ID}
	}
	if len(seen) != total {
		t.Fatalf("翻页共取到 %d 条，期望 %d（漏了）", len(seen), total)
	}
}

// TestPostPGRepo_AddReactionConcurrentSingleRow 验收：真并发 AddReaction 只产生一行。
//
// 这是本仓储最值得守住的一条：唯一性必须来自数据库唯一索引，
// 不是来自「先查后插」。64 个 goroutine 同时插同一个键，
// 应当**没有报错**、恰好 1 个拿到 created=true，且表里恰好 1 行。
//
// 三条断言是分开的，因为它们各自对应一种不同的坏实现：
//   - 出现 23505 唯一冲突 → 实现是「先 SELECT 再 INSERT」，慢一步的请求直接撞索引；
//   - created=true 多于 1 个 → 实现没做任何去重；
//   - 表里多于 1 行 → 去重在应用层做、但并发下漏了。
//
// 并发度取 64 而不是 20 是实测结论：20 个 goroutine 时「先查后插」也能
// 侥幸全不冲突（测试假通过，实测跑 8 次全绿）；64 个才稳定暴露，
// 实测 5 次全部抓到 23505。
func TestPostPGRepo_AddReactionConcurrentSingleRow(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	const targetID = int64(4242)
	const userID = int64(77)
	const goroutines = 64

	var wg sync.WaitGroup
	created := make([]bool, goroutines)
	errs := make([]error, goroutines)
	start := make(chan struct{})

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 尽量让它们同时开跑
			created[i], errs[i] = repo.AddReaction(ctx, &post.Reaction{
				TargetType: post.TargetPost,
				TargetID:   targetID,
				Kind:       post.ReactionLike,
				UserID:     userID,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	for i := 0; i < goroutines; i++ {
		if errs[i] != nil {
			t.Fatalf("并发 AddReaction 第 %d 个失败（期望幂等不报错）：%v", i, errs[i])
		}
		if created[i] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("并发 AddReaction 应恰好 1 个返回 created=true，实际 %d 个", createdCount)
	}

	// 物理行数也必须恰好 1：created 计数对但表里两行同样是 bug。
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM post_reactions
		  WHERE target_type = $1 AND target_id = $2 AND reaction = $3 AND user_id = $4`,
		string(post.TargetPost), targetID, string(post.ReactionLike), userID).Scan(&rows); err != nil {
		t.Fatalf("数反应行：%v", err)
	}
	if rows != 1 {
		t.Fatalf("post_reactions 应恰好 1 行，实际 %d 行", rows)
	}

	// 计数也应为 1。
	likes, favs, err := repo.ReactionCounts(ctx, post.TargetPost, targetID)
	if err != nil {
		t.Fatalf("ReactionCounts: %v", err)
	}
	if likes != 1 || favs != 0 {
		t.Fatalf("计数应为 likes=1 favorites=0，实际 likes=%d favorites=%d", likes, favs)
	}
}

// TestPostPGRepo_Reaction_CRUDAndCounts 验收反应的基本语义与两类计数。
func TestPostPGRepo_Reaction_CRUDAndCounts(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	const targetID = int64(1001)
	// 3 个用户点赞、2 个用户收藏（其中 u1 同时点赞与收藏）。
	for _, u := range []int64{1, 2, 3} {
		if created, err := repo.AddReaction(ctx, &post.Reaction{
			TargetType: post.TargetPost, TargetID: targetID,
			Kind: post.ReactionLike, UserID: u,
		}); err != nil || !created {
			t.Fatalf("AddReaction like u=%d created=%v err=%v", u, created, err)
		}
	}
	for _, u := range []int64{1, 2} {
		if created, err := repo.AddReaction(ctx, &post.Reaction{
			TargetType: post.TargetPost, TargetID: targetID,
			Kind: post.ReactionFavorite, UserID: u,
		}); err != nil || !created {
			t.Fatalf("AddReaction favorite u=%d created=%v err=%v", u, created, err)
		}
	}

	// 重复点赞：created=false，计数不变。
	created, err := repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: targetID,
		Kind: post.ReactionLike, UserID: 1,
	})
	if err != nil {
		t.Fatalf("重复 AddReaction: %v", err)
	}
	if created {
		t.Fatalf("重复点赞应返回 created=false")
	}

	likes, favs, err := repo.ReactionCounts(ctx, post.TargetPost, targetID)
	if err != nil {
		t.Fatalf("ReactionCounts: %v", err)
	}
	if likes != 3 || favs != 2 {
		t.Fatalf("计数应为 likes=3 favorites=2，实际 likes=%d favorites=%d", likes, favs)
	}

	// HasReaction 区分 kind：u3 点赞但没收藏。
	if ok, err := repo.HasReaction(ctx, post.TargetPost, targetID, post.ReactionLike, 3); err != nil || !ok {
		t.Fatalf("u3 应已点赞，ok=%v err=%v", ok, err)
	}
	if ok, err := repo.HasReaction(ctx, post.TargetPost, targetID, post.ReactionFavorite, 3); err != nil || ok {
		t.Fatalf("u3 不应收藏，ok=%v err=%v", ok, err)
	}

	// 靶子类型隔离：comment 靶子的计数不受 post 影响。
	if likes, favs, err := repo.ReactionCounts(ctx, post.TargetComment, targetID); err != nil || likes != 0 || favs != 0 {
		t.Fatalf("comment 靶子计数应为 0/0，实际 %d/%d err=%v", likes, favs, err)
	}

	// RemoveReaction 幂等：删两次，第二次 removed=false。
	removed, err := repo.RemoveReaction(ctx, post.TargetPost, targetID, post.ReactionLike, 3)
	if err != nil || !removed {
		t.Fatalf("首次删除应 removed=true，实际 removed=%v err=%v", removed, err)
	}
	removed, err = repo.RemoveReaction(ctx, post.TargetPost, targetID, post.ReactionLike, 3)
	if err != nil || removed {
		t.Fatalf("重复删除应 removed=false，实际 removed=%v err=%v", removed, err)
	}

	likes, favs, _ = repo.ReactionCounts(ctx, post.TargetPost, targetID)
	if likes != 2 || favs != 2 {
		t.Fatalf("删除后计数应为 likes=2 favorites=2，实际 likes=%d favorites=%d", likes, favs)
	}
}

// TestPostPGRepo_RepliesOrdering 验收留言按 publishedAt 升序、同刻按 id 升序。
func TestPostPGRepo_RepliesOrdering(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	p := mustPgPost(t, repo, post.BoardCourtyard, "有留言的帖子", 9)

	// 三条同刻 + 一条更早：同刻按 id 升序，最早的那条排最前。
	early := &post.Reply{PostID: p.ID, Body: "最早", AuthorID: 1,
		PublishedAt: pgTestBaseTime.Add(-time.Hour)}
	if err := repo.CreateReply(ctx, early); err != nil {
		t.Fatalf("CreateReply(early): %v", err)
	}
	var sameMoment []int64
	for i := 0; i < 3; i++ {
		rp := &post.Reply{PostID: p.ID, Body: "同刻", AuthorID: int64(i + 2),
			PublishedAt: pgTestBaseTime}
		if err := repo.CreateReply(ctx, rp); err != nil {
			t.Fatalf("CreateReply(同刻 %d): %v", i, err)
		}
		sameMoment = append(sameMoment, rp.ID)
	}

	got, err := repo.ListReplies(ctx, p.ID, 0)
	if err != nil {
		t.Fatalf("ListReplies: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("应有 4 条留言，实际 %d", len(got))
	}
	if got[0].ID != early.ID {
		t.Fatalf("最早的留言应排第一，实际首条 id=%d（期望 %d）", got[0].ID, early.ID)
	}
	for i, wantID := range sameMoment {
		if got[i+1].ID != wantID {
			t.Fatalf("同刻留言应按 id 升序：第 %d 位期望 %d，实际 %d", i+1, wantID, got[i+1].ID)
		}
	}

	// limit 生效。
	if limited, err := repo.ListReplies(ctx, p.ID, 2); err != nil || len(limited) != 2 {
		t.Fatalf("limit=2 应返回 2 条，实际 %d err=%v", len(limited), err)
	}

	// 软删的留言不出现在列表里，但仍能按 ID 取到。
	_, err = pool.Exec(ctx, `UPDATE post_replies SET deleted_at = now() WHERE id = $1`, early.ID)
	if err != nil {
		t.Fatalf("软删留言：%v", err)
	}
	got, _ = repo.ListReplies(ctx, p.ID, 0)
	if len(got) != 3 {
		t.Fatalf("软删后应剩 3 条，实际 %d", len(got))
	}
	found, err := repo.FindReplyByID(ctx, early.ID)
	if err != nil {
		t.Fatalf("FindReplyByID(已软删): %v", err)
	}
	if found.DeletedAt == nil {
		t.Fatalf("FindReplyByID 应带回 deletedAt")
	}
	if _, err := repo.FindReplyByID(ctx, 99999999); err == nil {
		t.Fatalf("不存在的留言应返回错误")
	}
}

// TestPostPGRepo_AttachmentsRoundTrip 验收 TEXT[] 往返（含空数组）。
func TestPostPGRepo_AttachmentsRoundTrip(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	p := &post.Post{
		Board: post.BoardFeedback, Title: "带附件", Body: "正文",
		Attachments: []string{"posts/a.jpg", "posts/b.png"},
		AuthorID:    5,
	}
	if err := repo.Create(ctx, p); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := repo.FindByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if len(got.Attachments) != 2 || got.Attachments[0] != "posts/a.jpg" || got.Attachments[1] != "posts/b.png" {
		t.Fatalf("附件往返不一致：%v", got.Attachments)
	}

	// nils 附件 → 落库空数组 → 读回空切片（不是 nil）。
	p2 := &post.Post{Board: post.BoardFeedback, Title: "无附件", Body: "正文", AuthorID: 5}
	if err := repo.Create(ctx, p2); err != nil {
		t.Fatalf("Create(no attachments): %v", err)
	}
	got2, err := repo.FindByID(ctx, p2.ID)
	if err != nil {
		t.Fatalf("FindByID(no attachments): %v", err)
	}
	if len(got2.Attachments) != 0 {
		t.Fatalf("无附件应为空，实际 %v", got2.Attachments)
	}
}

// TestPostPGRepo_Update 验收 Update 只改可写字段、保留 publishedAt/authorID。
func TestPostPGRepo_Update(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	p := mustPgPost(t, repo, post.BoardFeedback, "原标题", 11)
	origPublished := p.PublishedAt

	editedAt := pgTestBaseTime.Add(time.Hour)
	upd := &post.Post{
		ID: p.ID, Board: post.BoardCourtyard, // board 不在可写集里，应被忽略
		Title: "新标题", Body: "新正文",
		Attachments: []string{"posts/new.jpg"},
		EditedAt:    &editedAt,
		AuthorID:    999, // 不可改
	}
	if err := repo.Update(ctx, upd); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, err := repo.FindByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if got.Title != "新标题" || got.Body != "新正文" || len(got.Attachments) != 1 {
		t.Fatalf("可写字段未更新：%+v", got)
	}
	if !got.PublishedAt.Equal(origPublished) {
		t.Fatalf("publishedAt 不应被 Update 改动：%v → %v", origPublished, got.PublishedAt)
	}
	if got.AuthorID != 11 {
		t.Fatalf("authorID 不应被 Update 改动，实际 %d", got.AuthorID)
	}
	if got.Board != post.BoardFeedback {
		t.Fatalf("board 不应被 Update 改动，实际 %q", got.Board)
	}
	if got.EditedAt == nil || !got.EditedAt.Equal(editedAt) {
		t.Fatalf("editedAt 应为 %v，实际 %v", editedAt, got.EditedAt)
	}
}

// ── 按域拆分后补入的共享 helper ──────────────────────────────
// mustPgPost 造一条帖子并断言成功。publishedAt 用基准时刻。
func mustPgPost(t *testing.T, repo *store.PostPGRepo, board post.Board, title string, authorID int64) *post.Post {
	t.Helper()
	return mustPgPostAt(t, repo, board, title, authorID, pgTestBaseTime)
}

// mustPgPostAt 造一条指定 publishedAt 的帖子。
func mustPgPostAt(t *testing.T, repo *store.PostPGRepo, board post.Board, title string, authorID int64, publishedAt time.Time) *post.Post {
	t.Helper()
	p := &post.Post{
		Board: board, Title: title, Body: "正文：" + title,
		AuthorID: authorID, PublishedAt: publishedAt,
	}
	if err := repo.Create(context.Background(), p); err != nil {
		t.Fatalf("Create(%q): %v", title, err)
	}
	if p.ID == 0 {
		t.Fatalf("Create(%q) 未回填 ID", title)
	}
	return p
}

// pgPostIDs 提取 ID 列表，只为让失败信息可读。
func pgPostIDs(ps []*post.Post) []int64 {
	out := make([]int64, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.ID)
	}
	return out
}

// TestPostMemoryRepo_HotRankingAndRecompute 验收内存仓储的热度初始化、点击、互动同步、
// ListHot 游标翻页与 RecomputeHotScores 窗口过滤。
func TestPostMemoryRepo_HotRankingAndRecompute(t *testing.T) {
	now := pgTestBaseTime
	repo := store.NewPostMemoryRepo(func() time.Time { return now })
	ctx := context.Background()

	p1 := &post.Post{Board: post.BoardFeedback, Title: "旧帖", Body: "b", AuthorID: 1, PublishedAt: now}
	if err := repo.Create(ctx, p1); err != nil {
		t.Fatalf("Create p1: %v", err)
	}
	if p1.HotScore <= 0 {
		t.Fatalf("Create 应初始化 HotScore > 0，实际 %v", p1.HotScore)
	}

	now = pgTestBaseTime.Add(time.Hour)
	p2 := &post.Post{Board: post.BoardFeedback, Title: "新帖", Body: "b", AuthorID: 2, PublishedAt: now}
	if err := repo.Create(ctx, p2); err != nil {
		t.Fatalf("Create p2: %v", err)
	}

	// 给旧帖 p1 增加点击、点赞、收藏、留言
	inc, err := repo.IncrementClick(ctx, p1.ID, now)
	if err != nil || inc.ClickCount != 1 {
		t.Fatalf("IncrementClick: got (%+v, %v)", inc, err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: p1.ID, Kind: post.ReactionLike, UserID: 10,
	}); err != nil {
		t.Fatalf("AddReaction like: %v", err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: p1.ID, Kind: post.ReactionFavorite, UserID: 10,
	}); err != nil {
		t.Fatalf("AddReaction favorite: %v", err)
	}
	rp := &post.Reply{PostID: p1.ID, Body: "r", AuthorID: 10, PublishedAt: now}
	if err := repo.CreateReply(ctx, rp); err != nil {
		t.Fatalf("CreateReply: %v", err)
	}

	got1, _ := repo.FindByID(ctx, p1.ID)
	if got1.ClickCount != 1 || got1.LikeCount != 1 || got1.FavoriteCount != 1 || got1.ReplyCount != 1 {
		t.Fatalf("互动计数不符：%+v", got1)
	}

	// ListHot：p1 排在 p2 前，游标分页不重不漏
	page1, err := repo.ListHot(ctx, post.BoardFeedback, post.HotCursor{}, 1)
	if err != nil || len(page1) != 1 || page1[0].ID != p1.ID {
		t.Fatalf("ListHot 第一页应为 p1，实际 %v err=%v", pgPostIDs(page1), err)
	}
	cur := post.HotCursor{HotScore: page1[0].HotScore, PublishedAt: page1[0].PublishedAt, ID: page1[0].ID}
	page2, err := repo.ListHot(ctx, post.BoardFeedback, cur, 1)
	if err != nil || len(page2) != 1 || page2[0].ID != p2.ID {
		t.Fatalf("ListHot 第二页应为 p2，实际 %v err=%v", pgPostIDs(page2), err)
	}

	// 取消点赞与软删评论同步递减
	if removed, err := repo.RemoveReaction(ctx, post.TargetPost, p1.ID, post.ReactionLike, 10); err != nil || !removed {
		t.Fatalf("RemoveReaction: %v %v", removed, err)
	}
	if err := repo.MarkReplyDeleted(ctx, rp.ID, now); err != nil {
		t.Fatalf("MarkReplyDeleted: %v", err)
	}
	// 幂等再删一次不应减成负数
	if err := repo.MarkReplyDeleted(ctx, rp.ID, now); err != nil {
		t.Fatalf("重复 MarkReplyDeleted: %v", err)
	}
	got1, _ = repo.FindByID(ctx, p1.ID)
	if got1.LikeCount != 0 || got1.ReplyCount != 0 {
		t.Fatalf("取消后应归零：like=%d reply=%d", got1.LikeCount, got1.ReplyCount)
	}

	// 软删后 IncrementClick 返回 not_found
	_ = repo.MarkDeleted(ctx, p2.ID, now)
	if _, err := repo.IncrementClick(ctx, p2.ID, now); err == nil {
		t.Fatal("已软删帖子 IncrementClick 应失败")
	}

	// RecomputeHotScores 仅更新窗口内未删帖
	n, err := repo.RecomputeHotScores(ctx, now.Add(24*time.Hour), 7*24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("RecomputeHotScores 应更新 1 条，实际 (%d, %v)", n, err)
	}
}

// TestPostPGRepo_HotRankingAndInteractions 验收 PG 仓储的点击、互动计数同事务维护、
// ListHot 排序及三元组游标分页。
func TestPostPGRepo_HotRankingAndInteractions(t *testing.T) {
	pool := newPostTrackPool(t)
	now := pgTestBaseTime
	repo := store.NewPostPGRepo(pool, func() time.Time { return now })
	ctx := context.Background()

	// 同刻发 3 条，外加 1 条更早但互动高的帖子
	oldHot := mustPgPostAt(t, repo, post.BoardFeedback, "早发高热", 1, now.Add(-2*time.Hour))
	if oldHot.HotScore <= 0 {
		t.Fatalf("Create 应初始化 hot_score > 0，实际 %v", oldHot.HotScore)
	}
	same1 := mustPgPostAt(t, repo, post.BoardFeedback, "同刻1", 2, now)
	same2 := mustPgPostAt(t, repo, post.BoardFeedback, "同刻2", 3, now)
	deleted := mustPgPostAt(t, repo, post.BoardFeedback, "已删帖", 4, now)
	if err := repo.MarkDeleted(ctx, deleted.ID, now); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}

	// 已软删 / 不存在的帖子 IncrementClick 返回 not_found
	if _, err := repo.IncrementClick(ctx, deleted.ID, now); err == nil {
		t.Fatal("已软删帖子 IncrementClick 应失败")
	}
	if _, err := repo.IncrementClick(ctx, 9999999, now); err == nil {
		t.Fatal("不存在的帖子 IncrementClick 应失败")
	}

	// 给 oldHot 点击 + 点赞 + 收藏 + 留言
	inc, err := repo.IncrementClick(ctx, oldHot.ID, now)
	if err != nil || inc.ClickCount != 1 {
		t.Fatalf("IncrementClick: (%+v, %v)", inc, err)
	}
	if created, err := repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: oldHot.ID, Kind: post.ReactionLike, UserID: 20,
	}); err != nil || !created {
		t.Fatalf("AddReaction like: (%v, %v)", created, err)
	}
	if created, err := repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: oldHot.ID, Kind: post.ReactionFavorite, UserID: 20,
	}); err != nil || !created {
		t.Fatalf("AddReaction favorite: (%v, %v)", created, err)
	}
	rp := &post.Reply{PostID: oldHot.ID, Body: "热评", AuthorID: 21, PublishedAt: now}
	if err := repo.CreateReply(ctx, rp); err != nil {
		t.Fatalf("CreateReply: %v", err)
	}

	got, err := repo.FindByID(ctx, oldHot.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if got.ClickCount != 1 || got.LikeCount != 1 || got.FavoriteCount != 1 || got.ReplyCount != 1 {
		t.Fatalf("PG 互动计数不符：%+v", got)
	}

	// ListHot 按页大小 2 翻完 3 条未删帖：顺序应为 oldHot -> same2 -> same1
	var all []*post.Post
	cur := post.HotCursor{}
	for page := 0; page < 5; page++ {
		rows, err := repo.ListHot(ctx, post.BoardFeedback, cur, 2)
		if err != nil {
			t.Fatalf("ListHot 第 %d 页：%v", page, err)
		}
		if len(rows) == 0 {
			break
		}
		all = append(all, rows...)
		last := rows[len(rows)-1]
		cur = post.HotCursor{HotScore: last.HotScore, PublishedAt: last.PublishedAt, ID: last.ID}
	}
	gotIDs := pgPostIDs(all)
	if len(gotIDs) != 3 || gotIDs[0] != oldHot.ID || gotIDs[1] != same2.ID || gotIDs[2] != same1.ID {
		t.Fatalf("ListHot 顺序应为 [%d %d %d]，实际 %v", oldHot.ID, same2.ID, same1.ID, gotIDs)
	}

	// 取消点赞与软删留言同步减 1
	if removed, err := repo.RemoveReaction(ctx, post.TargetPost, oldHot.ID, post.ReactionLike, 20); err != nil || !removed {
		t.Fatalf("RemoveReaction: (%v, %v)", removed, err)
	}
	if err := repo.MarkReplyDeleted(ctx, rp.ID, now); err != nil {
		t.Fatalf("MarkReplyDeleted: %v", err)
	}
	got, _ = repo.FindByID(ctx, oldHot.ID)
	if got.LikeCount != 0 || got.ReplyCount != 0 {
		t.Fatalf("取消后 like/reply 应为 0，实际 like=%d reply=%d", got.LikeCount, got.ReplyCount)
	}
}

// TestPostPGRepo_RecomputeHotScoresReconciles 验收 PG 定时重算能从明细表对账校准计数并尊重时间窗口。
func TestPostPGRepo_RecomputeHotScoresReconciles(t *testing.T) {
	pool := newPostTrackPool(t)
	now := pgTestBaseTime
	repo := store.NewPostPGRepo(pool, func() time.Time { return now })
	ctx := context.Background()

	recent := mustPgPostAt(t, repo, post.BoardCourtyard, "近期帖", 1, now.Add(-2*24*time.Hour))
	ancient := mustPgPostAt(t, repo, post.BoardCourtyard, "超窗老帖", 2, now.Add(-60*24*time.Hour))

	// 建立真实互动（1 赞、1 藏、1 评）
	_, _ = repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: recent.ID, Kind: post.ReactionLike, UserID: 1,
	})
	_, _ = repo.AddReaction(ctx, &post.Reaction{
		TargetType: post.TargetPost, TargetID: recent.ID, Kind: post.ReactionFavorite, UserID: 2,
	})
	_ = repo.CreateReply(ctx, &post.Reply{PostID: recent.ID, Body: "ok", AuthorID: 3, PublishedAt: now})

	// 人工把 recent 的冗余计数篡改成脏值、把 ancient 的 hot_score 改成特定哨兵值
	if _, err := pool.Exec(ctx,
		`UPDATE posts SET like_count = 99, favorite_count = 88, reply_count = 77, hot_score = 999 WHERE id = $1`,
		recent.ID); err != nil {
		t.Fatalf("篡改 recent 脏数据：%v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE posts SET hot_score = 0.12345 WHERE id = $1`, ancient.ID); err != nil {
		t.Fatalf("设置 ancient 哨兵值：%v", err)
	}

	// 重算 30 天窗口：只应更新 recent 1 行，且对账校准回 1/1/1
	updated, err := repo.RecomputeHotScores(ctx, now, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("RecomputeHotScores: %v", err)
	}
	if updated != 1 {
		t.Fatalf("应更新 1 条窗口内帖子，实际 %d", updated)
	}

	gotRecent, _ := repo.FindByID(ctx, recent.ID)
	if gotRecent.LikeCount != 1 || gotRecent.FavoriteCount != 1 || gotRecent.ReplyCount != 1 {
		t.Fatalf("对账校准后计数应为 1/1/1，实际 like=%d fav=%d reply=%d",
			gotRecent.LikeCount, gotRecent.FavoriteCount, gotRecent.ReplyCount)
	}
	if gotRecent.HotScore >= 999 || gotRecent.HotScore <= 0 {
		t.Fatalf("对账后 hot_score 应被重算，实际 %v", gotRecent.HotScore)
	}

	gotAncient, _ := repo.FindByID(ctx, ancient.ID)
	if gotAncient.HotScore != 0.12345 {
		t.Fatalf("超窗老帖 hot_score 不应被改动，实际 %v", gotAncient.HotScore)
	}
}

// TestPostPGRepo_ReceivedSummaryAndInteractions 验收 0038 迁移后 PG 侧的获赞/收藏汇总、
// 匿名标记读写、排除自赞自藏及明细游标分页。
func TestPostPGRepo_ReceivedSummaryAndInteractions(t *testing.T) {
	pool := newPostTrackPool(t)
	cst := time.FixedZone("CST", 8*3600)
	cur := time.Date(2026, 12, 14, 23, 0, 0, 0, cst)
	repo := store.NewPostPGRepo(pool, func() time.Time { return cur })
	ctx := context.Background()

	p := &post.Post{
		Board: post.BoardCourtyard, Title: "作品A", Body: "正文",
		Attachments: []string{"posts/cover.jpg"},
		AuthorID:    100, PublishedAt: cur,
	}
	if err := repo.Create(ctx, p); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 昨天：200 实名点赞，作者 100 自赞（应被排除）
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p.ID, Kind: post.ReactionLike, UserID: 200}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p.ID, Kind: post.ReactionLike, UserID: 100}); err != nil {
		t.Fatal(err)
	}

	// 今天：300 匿名点赞 + 匿名收藏
	cur = time.Date(2026, 12, 15, 9, 0, 0, 0, cst)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p.ID, Kind: post.ReactionLike, UserID: 300, Anonymous: true}); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p.ID, Kind: post.ReactionFavorite, UserID: 300, Anonymous: true}); err != nil {
		t.Fatal(err)
	}

	todayStart := time.Date(2026, 12, 15, 0, 0, 0, 0, cst)
	sum, err := repo.ReceivedSummary(ctx, 100, todayStart, 10)
	if err != nil {
		t.Fatalf("ReceivedSummary: %v", err)
	}
	if sum.TodayLikes != 1 || sum.TodayFavorites != 1 || sum.TotalLikes != 2 || sum.TotalFavorites != 1 {
		t.Fatalf("PG 汇总计数不符：%+v", sum)
	}
	if len(sum.Watchers) != 2 || !sum.Watchers[0].Anonymous || sum.Watchers[0].InteractionCount != 2 {
		t.Fatalf("PG watchers 排序或匿名标记不符：%+v", sum.Watchers)
	}

	// 明细分页（all 共 3 条：limit=2 分两页）
	page1, err := repo.ListReceivedInteractions(ctx, 100, "", post.InteractionCursor{}, 2)
	if err != nil || len(page1) != 2 {
		t.Fatalf("page1 失败: len=%d err=%v", len(page1), err)
	}
	if !page1[0].Anonymous || page1[0].Kind != post.ReactionFavorite {
		t.Fatalf("page1 首条应为 300 的匿名收藏：%+v", page1[0])
	}
	page2, err := repo.ListReceivedInteractions(ctx, 100, "", post.InteractionCursor{CreatedAt: page1[1].CreatedAt, ID: page1[1].ID}, 2)
	if err != nil || len(page2) != 1 || page2[0].ActorID != 200 || page2[0].Anonymous {
		t.Fatalf("page2 应剩 200 的实名点赞：%+v err=%v", page2, err)
	}
}

// TestPostPGRepo_MyInteractions 验收发起侧「我的点赞/收藏/评论」在 PG 侧的
// 筛选、游标分页、软删排除、匿名自见与评论点赞现算。
func TestPostPGRepo_MyInteractions(t *testing.T) {
	pool := newPostTrackPool(t)
	cur := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	repo := store.NewPostPGRepo(pool, func() time.Time { return cur })
	ctx := context.Background()

	p1 := &post.Post{
		Board: post.BoardCourtyard, Title: "作品1", Body: "正文",
		Attachments: []string{"posts/cover.jpg"}, AuthorID: 100,
		PublishedAt: cur, ClickCount: 5, LikeCount: 3, FavoriteCount: 2, ReplyCount: 4,
	}
	if err := repo.Create(ctx, p1); err != nil {
		t.Fatal(err)
	}
	p2 := &post.Post{
		Board: post.BoardFeedback, Title: "作品2", Body: "正文",
		AuthorID: 100, PublishedAt: cur,
	}
	if err := repo.Create(ctx, p2); err != nil {
		t.Fatal(err)
	}
	p3 := &post.Post{
		Board: post.BoardCourtyard, Title: "软删作品", Body: "正文",
		AuthorID: 100, PublishedAt: cur,
	}
	if err := repo.Create(ctx, p3); err != nil {
		t.Fatal(err)
	}

	// 用户 300 的 5 条反应（含匿名、含软删帖上的、含同刻并列）。
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p1.ID, Kind: post.ReactionLike, UserID: 300, Anonymous: true}); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p1.ID, Kind: post.ReactionFavorite, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p2.ID, Kind: post.ReactionLike, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p3.ID, Kind: post.ReactionLike, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p3.ID, Kind: post.ReactionFavorite, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p2.ID, Kind: post.ReactionFavorite, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetPost, TargetID: p1.ID, Kind: post.ReactionLike, UserID: 400}); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkDeleted(ctx, p3.ID, cur); err != nil {
		t.Fatal(err)
	}

	all, err := repo.ListMyReactions(ctx, 300, "", post.InteractionCursor{}, 10)
	if err != nil || len(all) != 4 {
		t.Fatalf("ListMyReactions(all) 期望 4 条，实际 %d err=%v", len(all), err)
	}
	// 同刻并列按 id DESC：后插入的 p2 收藏在前。
	if all[0].Kind != post.ReactionFavorite || all[0].Post.ID != p2.ID {
		t.Fatalf("同刻应按 id DESC 排序：%+v", all[0])
	}
	if all[3].Post.ID != p1.ID || all[3].Kind != post.ReactionLike {
		t.Fatalf("首条匿名点赞应可见：%+v", all[3])
	}
	if all[3].Post.LikeCount != 3 || all[3].Post.FavoriteCount != 2 ||
		all[3].Post.ReplyCount != 4 || all[3].Post.ClickCount != 5 ||
		len(all[3].Post.Attachments) != 1 || all[3].Post.Attachments[0] != "posts/cover.jpg" {
		t.Fatalf("帖子摘要/计数不符：%+v", all[3].Post)
	}
	likes, err := repo.ListMyReactions(ctx, 300, post.ReactionLike, post.InteractionCursor{}, 10)
	if err != nil || len(likes) != 2 {
		t.Fatalf("ListMyReactions(like) 期望 2 条，实际 %d err=%v", len(likes), err)
	}
	favs, err := repo.ListMyReactions(ctx, 300, post.ReactionFavorite, post.InteractionCursor{}, 10)
	if err != nil || len(favs) != 2 {
		t.Fatalf("ListMyReactions(favorite) 期望 2 条，实际 %d err=%v", len(favs), err)
	}
	// 游标翻页：limit=2 两页无重复无遗漏
	page1, err := repo.ListMyReactions(ctx, 300, "", post.InteractionCursor{}, 2)
	if err != nil || len(page1) != 2 {
		t.Fatalf("reactions page1 失败: %d err=%v", len(page1), err)
	}
	page2, err := repo.ListMyReactions(ctx, 300, "", post.InteractionCursor{CreatedAt: page1[1].CreatedAt, ID: page1[1].ID}, 2)
	if err != nil || len(page2) != 2 || page2[0].ID != all[2].ID || page2[1].ID != all[3].ID {
		t.Fatalf("reactions page2 不符：%+v err=%v", page2, err)
	}

	// 用户 300 的 3 条评论（c1/c2 同刻；c3 在软删帖上；另有一条软删评论）。
	cur = cur.Add(5 * time.Minute)
	c1 := &post.Reply{PostID: p1.ID, AuthorID: 300, Body: "评论1"}
	if err := repo.CreateReply(ctx, c1); err != nil {
		t.Fatal(err)
	}
	c2 := &post.Reply{PostID: p1.ID, ParentReplyID: c1.ID, AuthorID: 300, Body: "回复2"}
	if err := repo.CreateReply(ctx, c2); err != nil {
		t.Fatal(err)
	}
	cur = cur.Add(time.Minute)
	c3 := &post.Reply{PostID: p3.ID, AuthorID: 300, Body: "软删帖评论"}
	if err := repo.CreateReply(ctx, c3); err != nil {
		t.Fatal(err)
	}
	c4 := &post.Reply{PostID: p1.ID, AuthorID: 300, Body: "待删评论"}
	if err := repo.CreateReply(ctx, c4); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkReplyDeleted(ctx, c4.ID, cur); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateReply(ctx, &post.Reply{PostID: p1.ID, AuthorID: 400, Body: "他人评论"}); err != nil {
		t.Fatal(err)
	}

	// 评论点赞：c1 被 300 与 400 赞；c2 仅被 400 赞 + 收藏（不计入 likeCount）。
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetComment, TargetID: c1.ID, Kind: post.ReactionLike, UserID: 300}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetComment, TargetID: c1.ID, Kind: post.ReactionLike, UserID: 400}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetComment, TargetID: c2.ID, Kind: post.ReactionLike, UserID: 400}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReaction(ctx, &post.Reaction{TargetType: post.TargetComment, TargetID: c2.ID, Kind: post.ReactionFavorite, UserID: 400}); err != nil {
		t.Fatal(err)
	}

	comments, err := repo.ListMyComments(ctx, 300, post.InteractionCursor{}, 10)
	if err != nil || len(comments) != 2 {
		t.Fatalf("ListMyComments 期望 2 条，实际 %d err=%v", len(comments), err)
	}
	if comments[0].ID != c2.ID || comments[1].ID != c1.ID {
		t.Fatalf("同刻评论应按 id DESC：%+v", comments)
	}
	if comments[0].LikeCount != 1 || comments[0].LikedByMe || comments[0].ParentReplyID != c1.ID {
		t.Fatalf("c2 点赞/父评论不符：%+v", comments[0])
	}
	if comments[1].LikeCount != 2 || !comments[1].LikedByMe || comments[1].ParentReplyID != 0 {
		t.Fatalf("c1 点赞/父评论不符：%+v", comments[1])
	}
	if comments[1].Post.ID != p1.ID || comments[1].Post.Board != post.BoardCourtyard ||
		comments[1].Post.LikeCount != 3 || len(comments[1].Post.Attachments) != 1 {
		t.Fatalf("评论关联帖子摘要不符：%+v", comments[1].Post)
	}
	cp1, err := repo.ListMyComments(ctx, 300, post.InteractionCursor{}, 1)
	if err != nil || len(cp1) != 1 {
		t.Fatalf("comments page1 失败: %d err=%v", len(cp1), err)
	}
	cp2, err := repo.ListMyComments(ctx, 300, post.InteractionCursor{CreatedAt: cp1[0].PublishedAt, ID: cp1[0].ID}, 1)
	if err != nil || len(cp2) != 1 || cp2[0].ID != c1.ID {
		t.Fatalf("comments page2 不符：%+v err=%v", cp2, err)
	}
}

// TestPostPGRepo_AddReportIdempotent 覆盖举报落库的 PG 语义：
// 同一举报人对同一靶子重复提交只留一行并返回 created=false；
// 不同举报人可分别上报；举报理由/说明原样保存。
func TestPostPGRepo_AddReportIdempotent(t *testing.T) {
	pool := newPostTrackPool(t)
	repo := store.NewPostPGRepo(pool, pgTestClock(pgTestBaseTime))
	ctx := context.Background()

	p := mustPgPost(t, repo, post.BoardFeedback, "被举报的帖子", 7)
	rep := &post.Report{
		TargetType: post.TargetPost, TargetID: p.ID, PostID: p.ID,
		ReporterID: 9, Reason: "垃圾广告", Note: "补充说明",
	}
	created, err := repo.AddReport(ctx, rep)
	if err != nil || !created || rep.ID <= 0 {
		t.Fatalf("首次举报应成功：created=%v id=%d err=%v", created, rep.ID, err)
	}

	dup := &post.Report{
		TargetType: post.TargetPost, TargetID: p.ID, PostID: p.ID,
		ReporterID: 9, Reason: "垃圾广告", Note: "改一下理由",
	}
	created, err = repo.AddReport(ctx, dup)
	if err != nil || created || dup.ID != 0 {
		t.Fatalf("重复举报应幂等且不回填 ID：created=%v id=%d err=%v", created, dup.ID, err)
	}

	other := &post.Report{
		TargetType: post.TargetPost, TargetID: p.ID, PostID: p.ID,
		ReporterID: 10, Reason: "其他违规",
	}
	created, err = repo.AddReport(ctx, other)
	if err != nil || !created {
		t.Fatalf("另一位举报人应可提交：created=%v err=%v", created, err)
	}

	var count int
	var reason, note string
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM post_reports WHERE target_type='post' AND target_id=$1`, p.ID,
	).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("应为 2 条举报记录，实际 %d", count)
	}
	if err := pool.QueryRow(ctx,
		`SELECT reason, note FROM post_reports WHERE reporter_id=9 AND target_id=$1`, p.ID,
	).Scan(&reason, &note); err != nil {
		t.Fatal(err)
	}
	if reason != "垃圾广告" || note != "补充说明" {
		t.Fatalf("举报内容不符：reason=%q note=%q", reason, note)
	}
}
