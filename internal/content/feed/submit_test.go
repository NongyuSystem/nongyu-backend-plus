package feed

// 二课帖回灌的测试。
//
// 用**真实上游字段名与格式**构造输入（2026-12-10 实抓）：
//   id="100000532"（string）、signupEndTime="2018-04-19 23:30:00.0"。
//
// 重点验证三件事：
//   1. 幂等（同一 id 重复提交只更新不新增）；
//   2. 单条脏数据只跳过那一条，不整批失败；
//   3. 时间解析失败时的降级行为（仍入库，但不参与临期/过期判定）。

import (
	"context"
	"errors"
	"testing"
	"time"
)

// testSubmitUserID 是测试用的提交者 id（非 0，便于断言溯字段被写进去）。
const testSubmitUserID int64 = 4242

func newSubmitService() (*Service, *MemoryRepo) {
	base := time.Date(2018, 4, 19, 23, 0, 0, 0, time.Local)
	repo := NewMemoryRepo().WithClock(func() time.Time { return base })
	return New(repo).WithClock(func() time.Time { return base }), repo
}

// realActivity 是一条真实形状的活动（字段名与值均来自实抓）。
func realActivity() ActivityInput {
	return ActivityInput{
		UpstreamID:    "100000532",
		Title:         "理学院第二届专业间篮球赛",
		Description:   "理学院学生会体育部举办篮球赛。",
		CoverURL:      "/userfiles/activityImgs//aid_100000532/x.jpeg",
		Addr:          "四川农业大学雅安校区三区篮球场",
		SignupEndTime: "2018-04-19 23:30:00.0",
		StartTime:     "2018-04-20 06:30:00.0",
		EndTime:       "2018-04-22 18:00:00.0",
		RealPeriod:    "0.00",
		StatusName:    "已发学时",
	}
}

// TestSubmitRealActivity 验证真实形状能入库并被正确分层。
func TestSubmitRealActivity(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()

	res, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, []ActivityInput{realActivity()})
	if err != nil {
		t.Fatalf("提交失败：%v", err)
	}
	if res.Accepted != 1 || res.Skipped != 0 {
		t.Fatalf("应接受 1 条，实际 accepted=%d skipped=%d reasons=%v",
			res.Accepted, res.Skipped, res.Reasons)
	}

	it, err := repo.FindByID(ctx, 1)
	if err != nil {
		t.Fatalf("取回失败：%v", err)
	}
	if it.Title != "理学院第二届专业间篮球赛" {
		t.Fatalf("标题不对：%q", it.Title)
	}
	if it.SourceType != SourceSecondclassPost {
		t.Fatalf("来源应为 secondclass_post，实际 %q", it.SourceType)
	}
	if it.SourceID != 100000532 {
		t.Fatalf("source_id 应为 100000532，实际 %d", it.SourceID)
	}
	// feed_at 用活动开始时间（2018-04-20 06:30）
	if it.FeedAt.Day() != 20 || it.FeedAt.Hour() != 6 || it.FeedAt.Minute() != 30 {
		t.Fatalf("feed_at 应用 startTime，实际 %v", it.FeedAt)
	}
	// 报名截止被解析
	if it.SignupEndAt == nil {
		t.Fatal("signupEndAt 应被解析")
	}
	if it.SignupEndAt.Day() != 19 || it.SignupEndAt.Hour() != 23 || it.SignupEndAt.Minute() != 30 {
		t.Fatalf("signupEndAt 不对：%v", it.SignupEndAt)
	}
}

// TestSubmitIsIdempotent 验证同 id 重复提交不产生重复条目。
func TestSubmitIsIdempotent(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, []ActivityInput{realActivity()}); err != nil {
			t.Fatalf("第 %d 次提交失败：%v", i+1, err)
		}
	}
	items, _, err := repo.List(ctx, Query{}, Cursor{}, 100)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(items) != 1 {
		t.Fatalf("重复提交应只有 1 条，实际 %d", len(items))
	}
}

// TestSubmitSkipsBadRowButKeepsOthers 验证单条脏数据不整批失败。
//
// 这是刻意的：否则客户端会反复重传同一批，永远卡在那一条上。
func TestSubmitSkipsBadRowButKeepsOthers(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()

	good := realActivity()
	bad := realActivity()
	bad.UpstreamID = "not-a-number"

	res, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, []ActivityInput{bad, good})
	if err != nil {
		t.Fatalf("单条脏数据不该让整批失败：%v", err)
	}
	if res.Accepted != 1 {
		t.Fatalf("应接受 1 条，实际 %d", res.Accepted)
	}
	if res.Skipped != 1 {
		t.Fatalf("应跳过 1 条，实际 %d", res.Skipped)
	}
	if len(res.Reasons) == 0 {
		t.Fatal("应给出跳过原因")
	}
	items, _, _ := repo.List(ctx, Query{}, Cursor{}, 10)
	if len(items) != 1 {
		t.Fatalf("好数据应已入库，实际 %d 条", len(items))
	}
}

// TestSubmitRejectsMissingID 验证缺 id 被跳过。
func TestSubmitRejectsMissingID(t *testing.T) {
	svc, _ := newSubmitService()
	a := realActivity()
	a.UpstreamID = ""

	res, err := svc.SubmitActivities(context.Background(), testSubmitUserID, ViaIngest, []ActivityInput{a})
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if res.Skipped != 1 || res.Accepted != 0 {
		t.Fatalf("应跳过，实际 accepted=%d skipped=%d", res.Accepted, res.Skipped)
	}
}

// TestSubmitRejectsMissingTitle 验证缺标题被跳过。
func TestSubmitRejectsMissingTitle(t *testing.T) {
	svc, _ := newSubmitService()
	a := realActivity()
	a.Title = "  "

	res, _ := svc.SubmitActivities(context.Background(), testSubmitUserID, ViaIngest, []ActivityInput{a})
	if res.Skipped != 1 {
		t.Fatalf("缺标题应跳过，实际 skipped=%d", res.Skipped)
	}
}

// TestSubmitSkipsUnparsableStartTime 验证 startTime 解析不了时跳过。
//
// 为什么跳过而不是降级：feed_at 依赖它排序，没有它就无法定位。
func TestSubmitSkipsUnparsableStartTime(t *testing.T) {
	svc, _ := newSubmitService()
	a := realActivity()
	a.StartTime = "2026-12-10T06:30:00+08:00" // 非实测格式

	res, _ := svc.SubmitActivities(context.Background(), testSubmitUserID, ViaIngest, []ActivityInput{a})
	if res.Skipped != 1 {
		t.Fatalf("startTime 格式不符应跳过，实际 skipped=%d accepted=%d",
			res.Skipped, res.Accepted)
	}
}

// TestSubmitKeepsItemWhenSignupEndMissing 验证缺报名截止仍入库。
//
// 报名截止只影响「临期加速 / 过期隐藏」，不影响能否进流。
func TestSubmitKeepsItemWhenSignupEndMissing(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()

	a := realActivity()
	a.SignupEndTime = "" // 上游部分活动可能没有

	res, err := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, []ActivityInput{a})
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if res.Accepted != 1 {
		t.Fatalf("应仍入库，实际 accepted=%d skipped=%d", res.Accepted, res.Skipped)
	}

	it, _ := repo.FindByID(ctx, 1)
	if it.SignupEndAt != nil {
		t.Fatal("缺报名截止时应为 nil")
	}
	// 应被当作常规内容，而不是过期
	if l := LayerOf(it, time.Date(2018, 4, 19, 23, 0, 0, 0, time.Local)); l != LayerNormal {
		t.Fatalf("缺截止时间应为 LayerNormal，实际 %v", l)
	}
}

// TestSubmitUsesEndTimeAsExpires 验证活动结束时间成为过期时间。
func TestSubmitUsesEndTimeAsExpires(t *testing.T) {
	svc, repo := newSubmitService()
	ctx := context.Background()

	res, _ := svc.SubmitActivities(ctx, testSubmitUserID, ViaIngest, []ActivityInput{realActivity()})
	if res.Accepted != 1 {
		t.Fatalf("应接受 1 条，实际 %d", res.Accepted)
	}

	it, _ := repo.FindByID(ctx, 1)
	if it.ExpiresAt == nil {
		t.Fatal("ExpiresAt 应由 endTime 设置")
	}
	if it.ExpiresAt.Day() != 22 || it.ExpiresAt.Hour() != 18 {
		t.Fatalf("ExpiresAt 应是 2018-04-22 18:00，实际 %v", it.ExpiresAt)
	}
}

// TestSubmitRejectsTooMany 验证单次上限。
func TestSubmitRejectsTooMany(t *testing.T) {
	svc, _ := newSubmitService()
	many := make([]ActivityInput, maxActivitiesPerSubmit+1)
	for i := range many {
		many[i] = realActivity()
		many[i].UpstreamID = itoaTest(int64(i + 1))
	}

	_, err := svc.SubmitActivities(context.Background(), testSubmitUserID, ViaIngest, many)
	if err == nil {
		t.Fatal("超上限必须报错")
	}
	if !errors.Is(err, ErrTooManyActivities) {
		t.Fatalf("应返回 ErrTooManyActivities，实际 %v", err)
	}
}

// TestSubmitEmptyReturnsZero 验证空提交返回零值且不报错。
func TestSubmitEmptyReturnsZero(t *testing.T) {
	svc, _ := newSubmitService()
	res, err := svc.SubmitActivities(context.Background(), testSubmitUserID, ViaIngest, nil)
	if err != nil {
		t.Fatalf("空提交不该报错：%v", err)
	}
	if res.Accepted != 0 || res.Skipped != 0 {
		t.Fatalf("空提交应全零，实际 %+v", res)
	}
}

// itoaTest 是测试内的小工具，避免为此引入 strconv 到生产文件。
func itoaTest(v int64) string {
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
