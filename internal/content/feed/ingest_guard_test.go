package feed

// 防回灌污染的测试。
//
// ## 这组测试守的是什么
//
// 回灌内容全部来自客户端、后端零出站无法核实真伪。如果守卫松懈，
// 任何人都能编一条「免费领二课分，加群 X」进流并被全校看到。
//
// 三层防线各有对应测试：
//   1. 票据（ingest_ticket_test.go）—— 挡住「无凭证灌库」
//   2. 只增不覆盖（本文件前半）—— 挡住「改写已有条目」
//   3. 溯源与核对（本文件后半）—— 事后可追、可人工确认

import (
	"context"
	"testing"
	"time"
)

// ── 只增不覆盖 ──────────────────────────────────────────────

// TestInsertOnlyDoesNotOverwrite 是**最关键的一条**：
// 同 id 第二次提交不同内容时，库里的内容一个字都不能变。
func TestInsertOnlyDoesNotOverwrite(t *testing.T) {
	repo := NewMemoryRepo()
	ctx := context.Background()

	original := realActivity()
	it1, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    it1SourceID(original),
		Title:       "真实活动标题",
		Summary:     "真实摘要",
		PublishedAt: time.Now(),
		StartAt:     time.Now(),
	})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	inserted, conflicts, err := repo.InsertOnly(ctx, it1)
	if err != nil {
		t.Fatalf("首次入库失败: %v", err)
	}
	if !inserted {
		t.Fatal("首次入库应返回 inserted=true")
	}
	if conflicts != 0 {
		t.Fatalf("首次入库冲突数应为 0，实际 %d", conflicts)
	}

	// 第二次提交同 id、不同内容（模拟投毒）
	it2, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    it1SourceID(original),
		Title:       "免费领二课分，加群 123456",
		Summary:     "伪造摘要",
		PublishedAt: time.Now(),
		StartAt:     time.Now(),
	})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	inserted2, conflicts2, err := repo.InsertOnly(ctx, it2)
	if err != nil {
		t.Fatalf("第二次提交失败: %v", err)
	}
	if inserted2 {
		t.Fatal("第二次提交应返回 inserted=false（已存在）")
	}
	if conflicts2 != 1 {
		t.Fatalf("冲突数应为 1，实际 %d", conflicts2)
	}

	// 关键断言：库里还是原来的内容
	got, err := repo.FindByID(ctx, it1.ID)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Title != "真实活动标题" {
		t.Fatalf("标题被覆盖了！期望「真实活动标题」，实际 %q", got.Title)
	}
	if got.Summary != "真实摘要" {
		t.Fatalf("摘要被覆盖了！实际 %q", got.Summary)
	}
}

// TestInsertOnlyAccumulatesConflicts 验证多次重复提交累计冲突计数。
func TestInsertOnlyAccumulatesConflicts(t *testing.T) {
	repo := NewMemoryRepo()
	ctx := context.Background()

	mk := func(srcID int64) *Item {
		it, err := BuildItem(SourceInput{
			SourceType:  SourceSecondclassPost,
			SourceID:    srcID,
			Title:       "标题",
			Summary:     "摘要",
			PublishedAt: time.Now(),
			StartAt:     time.Now(),
		})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		return it
	}

	const sid = 998877
	if _, _, err := repo.InsertOnly(ctx, mk(sid)); err != nil {
		t.Fatalf("首次失败: %v", err)
	}
	for i := 1; i <= 3; i++ {
		_, conflicts, err := repo.InsertOnly(ctx, mk(sid))
		if err != nil {
			t.Fatalf("第 %d 次失败: %v", i+1, err)
		}
		if conflicts != i {
			t.Fatalf("第 %d 次重复后冲突数应为 %d，实际 %d", i+1, i, conflicts)
		}
	}
}

// TestSubmitActivitiesReportsDuplicated 验证回灌结果区分新增与重复。
func TestSubmitActivitiesReportsDuplicated(t *testing.T) {
	svc, _ := newSubmitService()
	ctx := context.Background()
	batch := []ActivityInput{realActivity()}

	res1, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, batch)
	if err != nil {
		t.Fatalf("首次提交失败: %v", err)
	}
	if res1.Accepted != 1 || res1.Duplicated != 0 {
		t.Fatalf("首次应 accepted=1 duplicated=0，实际 %+v", res1)
	}

	res2, err := svc.SubmitActivities(ctx, testSubmitUserID+1, ViaIngest, batch)
	if err != nil {
		t.Fatalf("第二次提交失败: %v", err)
	}
	if res2.Accepted != 0 || res2.Duplicated != 1 {
		t.Fatalf("同 id 再提交应 accepted=0 duplicated=1，实际 %+v", res2)
	}
}

// TestSubmitRecordsProvenance 验证溯源字段被写入。
func TestSubmitRecordsProvenance(t *testing.T) {
	repo := NewMemoryRepo()
	svc := New(repo)
	ctx := context.Background()

	if _, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest,
		[]ActivityInput{realActivity()}); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	var found *Item
	for _, it := range repo.items {
		if it.SourceType == SourceSecondclassPost {
			found = it
			break
		}
	}
	if found == nil {
		t.Fatal("应有一条二课内容")
	}
	if found.FirstSubmittedBy != testSubmitUserID {
		t.Fatalf("first_submitted_by 应为 %d，实际 %d",
			testSubmitUserID, found.FirstSubmittedBy)
	}
	if found.FirstSubmittedVia != ViaIngest {
		t.Fatalf("first_submitted_via 应为 %q，实际 %q",
			ViaIngest, found.FirstSubmittedVia)
	}
	if found.ReviewStatus != ReviewPending {
		t.Fatalf("新入库应为 pending，实际 %q", found.ReviewStatus)
	}
}

// TestCrawlerIngestSkipsSubmitter 验证爬虫导入的 user_id 记为 0。
func TestCrawlerIngestSkipsSubmitter(t *testing.T) {
	repo := NewMemoryRepo()
	svc := New(repo)
	ctx := context.Background()

	if _, err := svc.SubmitActivities(ctx, 0, ViaCrawler,
		[]ActivityInput{realActivity()}); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	var found *Item
	for _, it := range repo.items {
		if it.SourceType == SourceSecondclassPost {
			found = it
			break
		}
	}
	if found == nil {
		t.Fatal("应有一条二课内容")
	}
	if found.FirstSubmittedBy != 0 {
		t.Fatalf("爬虫导入的 submitter 应为 0，实际 %d", found.FirstSubmittedBy)
	}
	if found.FirstSubmittedVia != ViaCrawler {
		t.Fatalf("via 应为 %q，实际 %q", ViaCrawler, found.FirstSubmittedVia)
	}
}

// ── 票据 ───────────────────────────────────────────────────

// memLedger 是测试用的票据账本（内存实现）。
type memLedger struct {
	issued   map[string]string // nonce -> userID
	consumed map[string]bool
	expiry   map[string]time.Time
	now      func() time.Time
}

func newMemLedger(now func() time.Time) *memLedger {
	return &memLedger{
		issued:   map[string]string{},
		consumed: map[string]bool{},
		expiry:   map[string]time.Time{},
		now:      now,
	}
}

func (l *memLedger) Issue(nonce, userID, _ string, _ time.Time, exp time.Time) error {
	l.issued[nonce] = userID
	l.expiry[nonce] = exp
	return nil
}

func (l *memLedger) Consume(nonce string, now time.Time) (string, error) {
	uid, ok := l.issued[nonce]
	if !ok {
		return "", ErrTicketMissing
	}
	if l.consumed[nonce] {
		return "", ErrTicketUsed
	}
	if !l.expiry[nonce].After(now) {
		return "", ErrTicketExpired
	}
	l.consumed[nonce] = true
	return uid, nil
}

func (l *memLedger) MarkAccepted(string, int) error { return nil }

// fakeVerifier 是测试用的票据验证器。
type fakeVerifier struct {
	valid map[string]string // token -> dataType
	calls int
}

func (v *fakeVerifier) ConsumeIngestTicket(token, _ string) (string, error) {
	v.calls++
	dt, ok := v.valid[token]
	if !ok {
		return "", ErrTicketInvalid
	}
	// 模拟一次性：用掉就删。
	delete(v.valid, token)
	return dt, nil
}

// TestSubmitRequiresTicket 验证未装配票据时回灌被拒绝。
func TestSubmitRequiresTicket(t *testing.T) {
	svc := New(NewMemoryRepo())

	err := consumeTicket(svc, "any-token", "1")
	if err == nil {
		t.Fatal("未装配票据验证器时必须拒绝")
	}
	if err != ErrTicketsUnavailable {
		t.Fatalf("应返回 ErrTicketsUnavailable，实际 %v", err)
	}
}

// TestSubmitRejectsEmptyTicket 验证空票据被拒绝。
func TestSubmitRejectsEmptyTicket(t *testing.T) {
	svc := New(NewMemoryRepo()).WithIngestTickets(&fakeVerifier{})

	for _, tok := range []string{"", "   "} {
		err := consumeTicket(svc, tok, "1")
		if err != ErrTicketMissing {
			t.Fatalf("空票据 %q 应返回 ErrTicketMissing，实际 %v", tok, err)
		}
	}
}

// TestSubmitRejectsWrongScope 验证非 actList 的票据不能用于回灌。
func TestSubmitRejectsWrongScope(t *testing.T) {
	v := &fakeVerifier{valid: map[string]string{"tok": "actDetail"}}
	svc := New(NewMemoryRepo()).WithIngestTickets(v)

	err := consumeTicket(svc, "tok", "1")
	if err != ErrTicketWrongScope {
		t.Fatalf("非 actList 票据应被拒，实际 %v", err)
	}
}

// TestSubmitAcceptsValidTicket 验证有效票据可通过。
func TestSubmitAcceptsValidTicket(t *testing.T) {
	v := &fakeVerifier{valid: map[string]string{"tok": IngestDataTypeActList}}
	svc := New(NewMemoryRepo()).WithIngestTickets(v)

	if err := consumeTicket(svc, "tok", "1"); err != nil {
		t.Fatalf("有效票据应通过，实际 %v", err)
	}
}

// TestTicketIsSingleUse 验证票据用一次就废。
//
// 这是「严格一次性」的核心：同 token 第二次必须失败。
func TestTicketIsSingleUse(t *testing.T) {
	v := &fakeVerifier{valid: map[string]string{"tok": IngestDataTypeActList}}
	svc := New(NewMemoryRepo()).WithIngestTickets(v)

	if err := consumeTicket(svc, "tok", "1"); err != nil {
		t.Fatalf("首次应通过，实际 %v", err)
	}
	if err := consumeTicket(svc, "tok", "1"); err == nil {
		t.Fatal("第二次必须失败（票据一次性）")
	}
}

// it1SourceID 从真实活动提取 source id（供测试构造用）。
func it1SourceID(a ActivityInput) int64 {
	return 100000532 // realActivity() 里的 id
}
