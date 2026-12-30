package app

import (
	"context"
	poststore "nongyu-backend-plus/internal/content/post/store"
	messagestore "nongyu-backend-plus/internal/message/store"
	"testing"
	"time"

	"nongyu-backend-plus/internal/app/notify"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/message"
	"nongyu-backend-plus/internal/platform"
)

// 本文件锁住「通知派生真的接上了」这件事。
//
// 背景：notifier / message.Emit / 编排层都写好了，但 5 个触发点曾一个都没接，
// 整套通知能力是死代码。纯单测（各域自己的测试）发现不了这种缺口——
// 它需要「跨域」的视角，所以测在装配层。

type nopClock struct{ now time.Time }

func (c nopClock) Now() time.Time { return c.now }

func newNotifyEnv(t *testing.T) (*post.Service, *message.Service, *notify.Notifier, *messagestore.MessageMemoryRepo) {
	t.Helper()
	clock := nopClock{now: time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}

	msgRepo := messagestore.NewMessageMemoryRepo(clock.Now)
	msgSvc := message.New(message.Options{
		Repo:  msgRepo,
		Clock: clock,
		// 收件人一律视为存在：本测试只关心派生链路，不关心存在性校验。
		UserExists: func(context.Context, int64) (bool, error) { return true, nil },
	})

	notifier := notify.New(notify.Options{
		Sink:     notifySink{svc: msgSvc},
		Capacity: 64,
	})

	postSvc := post.New(post.Options{
		Repo:  poststore.NewPostMemoryRepo(clock.Now),
		Clock: clock,
	})
	postSvc.SetNotifyHook(postNotifyAdapter{posts: postSvc, notify: notifier}.Handle)

	return postSvc, msgSvc, notifier, msgRepo
}

// TestNotify_PostReplyNotifiesAuthor 覆盖触发点 1：帖子被回复 → 通知帖主。
func TestNotify_PostReplyNotifiesAuthor(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	// 用户 7 发帖，用户 9 回复。
	p, err := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "求助", Body: "正文"})
	if err != nil {
		t.Fatalf("发帖失败：%v", err)
	}
	if _, err := postSvc.AddReply(ctx, 9, p.ID, 0, "我来答"); err != nil {
		t.Fatalf("回复失败：%v", err)
	}
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 1 {
		t.Fatalf("帖主应收到 1 条通知，实际 %d 条", len(rows))
	}
	if rows[0].SourceDomain != "post" {
		t.Fatalf("来源域应为 post，得到 %q", rows[0].SourceDomain)
	}
	if rows[0].Kind != message.KindNotification {
		t.Fatalf("kind 应为通知，得到 %q", rows[0].Kind)
	}
}

// TestNotify_SelfReplyProducesNothing 覆盖 Q5：自己回复自己不产生通知。
func TestNotify_SelfReplyProducesNothing(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	// 作者自己回复自己
	if _, err := postSvc.AddReply(ctx, 7, p.ID, 0, "自己回自己"); err != nil {
		t.Fatalf("回复失败：%v", err)
	}
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 0 {
		t.Fatalf("自己回复自己不该产生通知，实际 %d 条", len(rows))
	}
}

// TestNotify_PostLikesMergeIntoSingleRow 覆盖 Q4：同一帖被不同人点赞合并成一行。
func TestNotify_PostLikesMergeIntoSingleRow(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	// 三个人分别点赞
	for _, uid := range []int64{9, 10, 11} {
		if err := postSvc.React(ctx, uid, "post", p.ID, "like", true); err != nil {
			t.Fatalf("点赞失败：%v", err)
		}
	}
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 1 {
		t.Fatalf("同帖被多人点赞应合并成 1 行，实际 %d 行", len(rows))
	}
	if rows[0].Hits != 3 {
		t.Fatalf("hits 应累加到 3，得到 %d", rows[0].Hits)
	}
}

// TestNotify_DuplicateLikeDoesNotRefire 覆盖幂等：重复点赞不再打扰帖主。
func TestNotify_DuplicateLikeDoesNotRefire(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	// 同一用户点两次（第二次是幂等 no-op）
	_ = postSvc.React(ctx, 9, "post", p.ID, "like", true)
	_ = postSvc.React(ctx, 9, "post", p.ID, "like", true)
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 1 {
		t.Fatalf("应只有 1 行，实际 %d 行", len(rows))
	}
	if rows[0].Hits != 1 {
		t.Fatalf("重复点赞不该累加 hits（repo 返回 created=false 时不触发），得到 %d", rows[0].Hits)
	}
}

// TestNotify_FavoriteDoesNotNotify 覆盖 Q1：收藏不在 5 个触发点内。
func TestNotify_FavoriteDoesNotNotify(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	if err := postSvc.React(ctx, 9, "post", p.ID, "favorite", true); err != nil {
		t.Fatalf("收藏失败：%v", err)
	}
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 0 {
		t.Fatalf("收藏不该产生通知，实际 %d 条", len(rows))
	}
}

// TestNotify_CommentLikeNotifiesReplyAuthor 覆盖触发点 3：留言被点赞 → 通知留言作者。
func TestNotify_CommentLikeNotifiesReplyAuthor(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	r, _ := postSvc.AddReply(ctx, 9, p.ID, 0, "我的留言") // 留言作者是 9

	// 用户 11 给留言点赞 → 应通知 9（不是帖主 7）
	if err := postSvc.React(ctx, 11, "comment", r.ID, "like", true); err != nil {
		t.Fatalf("留言点赞失败：%v", err)
	}
	notifier.Flush()

	// 留言作者 9 收到
	rows9, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 9}, message.PageCursor{}, 10)
	if len(rows9) != 1 {
		t.Fatalf("留言作者应收到 1 条通知，实际 %d 条", len(rows9))
	}
	// 帖主 7 不该收到（他只收到了「被回复」那条）
	rows7, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	for _, r := range rows7 {
		if r.SourceObjectID == "like:comment:"+itoa(r.ID) {
			t.Fatal("留言点赞不该通知帖主")
		}
	}
}

// TestNotify_DisabledHookIsSafe 保证未装钩子时不 panic。
func TestNotify_DisabledHookIsSafe(t *testing.T) {
	clock := nopClock{now: time.Now()}
	svc := post.New(post.Options{Repo: poststore.NewPostMemoryRepo(clock.Now), Clock: clock})
	ctx := context.Background()
	// 没有 SetNotifyHook：发帖与回复都应正常，不 panic
	p, err := svc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "t", Body: "b"})
	if err != nil {
		t.Fatalf("无钩子时发帖应成功：%v", err)
	}
	if _, err := svc.AddReply(ctx, 9, p.ID, 0, "x"); err != nil {
		t.Fatalf("无钩子时回复应成功：%v", err)
	}
	_ = platform.NewMemoryObjectStore // 保持 import 使用
}

// TestNotify_PostReportNotifiesAuthorAndMerges 覆盖举报通知：
// 帖子被举报 → 通知帖主；重复举报不重复提醒；通知里不带举报人身份与举报内容。
func TestNotify_PostReportNotifiesAuthorAndMerges(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, err := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "被举报的帖子", Body: "正文"})
	if err != nil {
		t.Fatalf("发帖失败：%v", err)
	}
	created, err := postSvc.ReportPost(ctx, 9, p.ID, post.ReportInput{
		Reason: "垃圾广告", Note: "举报人补充说明（不得下发）",
	})
	if err != nil || !created {
		t.Fatalf("首次举报应成功且 created=true：created=%v err=%v", created, err)
	}

	// 同一举报人重复举报：幂等 no-op，不再触发通知。
	created, err = postSvc.ReportPost(ctx, 9, p.ID, post.ReportInput{Reason: "垃圾广告"})
	if err != nil || created {
		t.Fatalf("重复举报应幂等 false/nil：created=%v err=%v", created, err)
	}

	// 另一举报人举报同一帖：通知按靶子合并为同一行（hits 累加），仍匿名。
	created, err = postSvc.ReportPost(ctx, 10, p.ID, post.ReportInput{Reason: "其他违规"})
	if err != nil || !created {
		t.Fatalf("第二位举报人应成功：created=%v err=%v", created, err)
	}
	notifier.Flush()

	rows, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	if len(rows) != 1 {
		t.Fatalf("帖主应只收到 1 条合并后的举报通知，实际 %d 条", len(rows))
	}
	m := rows[0]
	if m.Title != "你的帖子被举报了" {
		t.Fatalf("举报通知标题不符：%q", m.Title)
	}
	if m.Body != "被举报的帖子" {
		t.Fatalf("举报通知正文应只含被举报内容快照，得到 %q", m.Body)
	}
	if m.SourceDomain != "post" || m.SourceObjectID != "report:post:"+itoa(p.ID) {
		t.Fatalf("举报通知来源不符：domain=%q source=%q", m.SourceDomain, m.SourceObjectID)
	}
	if m.SenderID != 0 {
		t.Fatalf("举报通知不得下发举报人身份，SenderID=%d", m.SenderID)
	}
	// 两位不同举报人合计 2 次（同一人重复那次不产生通知）→ hits=2。
	// 若重复举报也触发，hits 会变成 3。
	if m.Hits != 2 {
		t.Fatalf("同帖被两位不同举报人举报应合并 hits=2，得到 %d", m.Hits)
	}
}

// TestNotify_CommentReportNotifiesCommentAuthor 覆盖评论举报：
// 只通知评论作者，不通知帖主；正文只带被举报评论快照。
func TestNotify_CommentReportNotifiesCommentAuthor(t *testing.T) {
	postSvc, _, notifier, msgRepo := newNotifyEnv(t)
	ctx := context.Background()

	p, _ := postSvc.Create(ctx, 7, post.CreateInput{Board: "feedback", Title: "帖子", Body: "正文"})
	r, err := postSvc.AddReply(ctx, 9, p.ID, 0, "被举报的评论")
	if err != nil {
		t.Fatalf("评论失败：%v", err)
	}
	created, err := postSvc.ReportComment(ctx, 11, p.ID, r.ID, post.ReportInput{Reason: "人身攻击"})
	if err != nil || !created {
		t.Fatalf("举报评论应成功且 created=true：created=%v err=%v", created, err)
	}
	notifier.Flush()

	rows9, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 9}, message.PageCursor{}, 10)
	if len(rows9) != 1 {
		t.Fatalf("评论作者应收到 1 条举报通知，实际 %d 条", len(rows9))
	}
	m := rows9[0]
	if m.Title != "你的评论被举报了" || m.Body != "被举报的评论" {
		t.Fatalf("评论举报通知文案不符：title=%q body=%q", m.Title, m.Body)
	}
	if m.SourceObjectID != "report:comment:"+itoa(r.ID) || m.SenderID != 0 {
		t.Fatalf("评论举报通知来源/匿名口径不符：source=%q sender=%d", m.SourceObjectID, m.SenderID)
	}

	// 帖主（用户 7）只收到评论产生的「被回复」通知，不应收到评论举报通知。
	rows7, _ := msgRepo.List(ctx, message.ListFilter{RecipientID: 7}, message.PageCursor{}, 10)
	for _, row := range rows7 {
		if row.SourceObjectID == "report:comment:"+itoa(r.ID) {
			t.Fatal("评论举报通知不应发给帖主")
		}
	}
}

// itoa 是测试内的小工具。
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
