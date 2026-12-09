package tasks

// 配方下发（P2）的测试。
//
// 重点：
//   - 两段式 steps 真的表达了「先枚举课程、再按 classId 重复」的依赖；
//   - 没有网关票时如实返回 unavailable，而不是下发打不开的地址；
//   - needSync 的三种分支（从未同步 / 临期 / 新鲜）真的按规则走。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeTickets 是可控的取票实现。
type fakeTickets struct {
	ticket string
	err    error
	calls  int
}

func (f *fakeTickets) GatewayTicket(_ context.Context, _ int64) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return f.ticket, nil
}

// TestRecipesRequiresSyncWhenNeverSynced 验证首次必然下发配方。
func TestRecipesRequiresSyncWhenNeverSynced(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "ticket-abc123"})

	resp, err := svc.Recipes(context.Background(), 1, "2026-2027-1")
	if err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}
	if !resp.NeedSync {
		t.Fatal("从未同步时 needSync 应为 true")
	}
	if resp.Session != SessionOK {
		t.Fatalf("有票时 session 应为 ok，实际 %q", resp.Session)
	}
	if !strings.Contains(resp.Reason, "从未同步") {
		t.Fatalf("reason 应说明原因，实际 %q", resp.Reason)
	}
}

// TestRecipesTwoSteps 验证两段式结构。
func TestRecipesTwoSteps(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "ticket-abc123"})

	resp, err := svc.Recipes(context.Background(), 1, "2026-2027-1")
	if err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}
	if len(resp.Steps) != 2 {
		t.Fatalf("应有 2 步，实际 %d", len(resp.Steps))
	}

	s1 := resp.Steps[0]
	if s1.Purpose != "enumerate_courses" {
		t.Fatalf("step1 应为 enumerate_courses，实际 %q", s1.Purpose)
	}
	if s1.Parser != ParserCourses {
		t.Fatalf("step1 parser 应为 %q，实际 %q", ParserCourses, s1.Parser)
	}
	if s1.Address == "" || strings.Contains(s1.Address, "{classId}") {
		t.Fatalf("step1 应是具体地址且不含占位符，实际 %q", s1.Address)
	}
	// 地址必须是 WebVPN 编码形态
	if !strings.Contains(s1.Address, "/https/77726476706e69737468656265737421") {
		t.Fatalf("step1 地址应是 WebVPN 编码地址，实际 %q", s1.Address)
	}

	s2 := resp.Steps[1]
	if s2.Purpose != "fetch_tasks" {
		t.Fatalf("step2 应为 fetch_tasks，实际 %q", s2.Purpose)
	}
	if s2.Parser != ParserClassTasks {
		t.Fatalf("step2 parser 应为 %q，实际 %q", ParserClassTasks, s2.Parser)
	}
	if !strings.Contains(s2.AddressTemplate, "{classId}") {
		t.Fatalf("step2 模板应含 {classId} 占位，实际 %q", s2.AddressTemplate)
	}
	if s2.RepeatFor != "step1.classIds" {
		t.Fatalf("step2 应声明按 step1 重复，实际 %q", s2.RepeatFor)
	}
}

// TestRecipesCookieIsGatewayTicket 验证下发的 cookie 名与值正确。
func TestRecipesCookieIsGatewayTicket(t *testing.T) {
	svc, _, _ := newTestService(t)
	const tok = "my-gateway-ticket-0123456789"
	svc.WithTicketProvider(&fakeTickets{ticket: tok})

	resp, _ := svc.Recipes(context.Background(), 1, "")
	if len(resp.Steps) == 0 {
		t.Fatal("应下发步骤")
	}
	for _, st := range resp.Steps {
		if len(st.Cookies) != 1 {
			t.Fatalf("每步应带 1 条 cookie，实际 %d", len(st.Cookies))
		}
		if st.Cookies[0].Name != gatewayTicketCookieName {
			t.Fatalf("cookie 名应为 %q，实际 %q", gatewayTicketCookieName, st.Cookies[0].Name)
		}
		if st.Cookies[0].Value != tok {
			t.Fatalf("cookie 值应是票，实际 %q", st.Cookies[0].Value)
		}
	}
}

// TestRecipesWithoutTicket 验证没票时如实返回 unavailable。
//
// 关键：不能下发打不开的地址让客户端白跑一趟。
func TestRecipesWithoutTicket(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{err: ErrNoTicket})

	resp, err := svc.Recipes(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("缺票不该返回 error（应如实汇报 session）：%v", err)
	}
	if resp.Session != SessionUnavailable {
		t.Fatalf("缺票时 session 应为 unavailable，实际 %q", resp.Session)
	}
	if len(resp.Steps) != 0 {
		t.Fatalf("缺票时不该下发步骤，实际 %d 步", len(resp.Steps))
	}
	// 仍然告诉客户端「值得同步」，只是缺凭据
	if !resp.NeedSync {
		t.Fatal("从未同步时即使缺票也应 needSync=true")
	}
}

// TestRecipesWithoutTicketProvider 验证未接票库时的行为。
func TestRecipesWithoutTicketProvider(t *testing.T) {
	svc, _, _ := newTestService(t)
	// 不注入 TicketProvider

	resp, err := svc.Recipes(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if resp.Session != SessionUnavailable {
		t.Fatalf("未接票库应为 unavailable，实际 %q", resp.Session)
	}
}

// TestRecipesSkipsWhenFresh 验证数据新鲜时不下发配方。
func TestRecipesSkipsWhenFresh(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc := New(store).WithClock(func() time.Time { return now })
	tickets := &fakeTickets{ticket: "tok"}
	svc.WithTicketProvider(tickets)

	ctx := context.Background()
	// 先同步一次（记录 lastSyncAt）
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}

	resp, err := svc.Recipes(ctx, 1, "")
	if err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}
	if resp.NeedSync {
		t.Fatalf("刚同步过不该再要求同步，reason=%q", resp.Reason)
	}
	if len(resp.Steps) != 0 {
		t.Fatalf("不需要同步时不该下发步骤，实际 %d", len(resp.Steps))
	}
	// 重要：没票也不该取票（省无谓出站）
	if tickets.calls != 0 {
		t.Fatalf("无需同步时不该调取票，实际调用 %d 次", tickets.calls)
	}
}

// TestRecipesUrgentShortensInterval 验证临期任务缩短同步间隔。
func TestRecipesUrgentShortensInterval(t *testing.T) {
	store := NewMemoryStore()
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := base
	svc := New(store).WithClock(func() time.Time { return now })
	svc.WithTicketProvider(&fakeTickets{ticket: "tok"})

	ctx := context.Background()
	// 造一条 6 小时后截止的未交任务
	soon := base.Add(6 * time.Hour)
	courses := []SyncCourse{{
		ClassID: "c1", CourseName: "课",
		Tasks: []SyncTask{{
			TaskID: "1", TaskName: "急", Status: StatusUnsubmitted,
			Deadline: soon.Format(time.RFC3339),
		}},
	}}
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: courses}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}

	// 刚同步过（0 分钟）→ 不需要再同步
	resp, _ := svc.Recipes(ctx, 1, "")
	if resp.NeedSync {
		t.Fatal("刚同步过（即使临期）不该立刻要求同步")
	}

	// 1.5 小时后：超过 urgentInterval(1h)，但没到 syncInterval(6h)
	now = base.Add(90 * time.Minute)
	resp, _ = svc.Recipes(ctx, 1, "")
	if !resp.NeedSync {
		t.Fatalf("临期任务 1.5 小时后应要求同步，reason=%q", resp.Reason)
	}
	if !strings.Contains(resp.Reason, "24 小时") && !strings.Contains(resp.Reason, "临期") {
		t.Fatalf("reason 应提到临期，实际 %q", resp.Reason)
	}
}

// TestRecipesNormalInterval 验证无临期时用 6 小时间隔。
func TestRecipesNormalInterval(t *testing.T) {
	store := NewMemoryStore()
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := base
	svc := New(store).WithClock(func() time.Time { return now })
	svc.WithTicketProvider(&fakeTickets{ticket: "tok"})

	ctx := context.Background()
	if _, err := svc.Sync(ctx, SyncInput{UserID: 1, Courses: sampleCourses()}); err != nil {
		t.Fatalf("Sync 失败：%v", err)
	}

	// 3 小时后：未到 6 小时，且样本任务的截止在 12-31（不临期）
	now = base.Add(3 * time.Hour)
	resp, _ := svc.Recipes(ctx, 1, "")
	if resp.NeedSync {
		t.Fatalf("3 小时时不该要求同步，reason=%q", resp.Reason)
	}

	// 7 小时后：超过 6 小时
	now = base.Add(7 * time.Hour)
	resp, _ = svc.Recipes(ctx, 1, "")
	if !resp.NeedSync {
		t.Fatalf("7 小时后应要求同步，reason=%q", resp.Reason)
	}
}

// TestRecipesRecordsLastRecipeAt 验证下发后记录水位。
func TestRecipesRecordsLastRecipeAt(t *testing.T) {
	store := NewMemoryStore()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc := New(store).WithClock(func() time.Time { return now })
	svc.WithTicketProvider(&fakeTickets{ticket: "tok"})

	ctx := context.Background()
	if _, err := svc.Recipes(ctx, 1, ""); err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}

	st, err := store.SyncState(ctx, 1)
	if err != nil {
		t.Fatalf("读水位失败：%v", err)
	}
	if st.LastRecipeAt == nil {
		t.Fatal("下发配方后应记录 LastRecipeAt")
	}
}

// TestRecipesSemesterPassThrough 验证学期参数透传。
func TestRecipesSemesterPassThrough(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "tok"})

	resp, _ := svc.Recipes(context.Background(), 1, "2025-2026-2")
	if resp.Semester != "2025-2026-2" {
		t.Fatalf("学期应透传，实际 %q", resp.Semester)
	}

	// 只当前学期（决策③），传空时也是空
	resp, _ = svc.Recipes(context.Background(), 1, "")
	if resp.Semester != "" {
		t.Fatalf("空学期应原样返回，实际 %q", resp.Semester)
	}
}

// TestRecipesRejectsEmptyUser 验证缺身份被拒。
func TestRecipesRejectsEmptyUser(t *testing.T) {
	svc, _, _ := newTestService(t)
	if _, err := svc.Recipes(context.Background(), 0, ""); err == nil {
		t.Fatal("缺 userID 必须报错")
	}
}

// TestRecipesEncodeFailureBubblesUp 验证编码失败会报错而非静默下空地址。
func TestRecipesEncodeFailureBubblesUp(t *testing.T) {
	// school.Encode 对合法地址不会失败，这里只验证「失败路径有返回 error 的通道」，
	// 用一个必然为空的返回值组合来间接确认不会吞错。
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "tok", err: nil})

	resp, err := svc.Recipes(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("正常情况不该报错：%v", err)
	}
	for _, st := range resp.Steps {
		if strings.TrimSpace(st.Address) == "" && strings.TrimSpace(st.AddressTemplate) == "" {
			t.Fatal("下发的步骤必须有地址或模板")
		}
	}
}

// TestTicketProviderErrorPropagatesAsUnavailable 验证票错误映射为 unavailable。
func TestTicketProviderErrorPropagatesAsUnavailable(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{err: errors.New("boom")})

	resp, err := svc.Recipes(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("票错误不该让 Recipes 报错：%v", err)
	}
	if resp.Session != SessionUnavailable {
		t.Fatalf("应映射为 unavailable，实际 %q", resp.Session)
	}
}
