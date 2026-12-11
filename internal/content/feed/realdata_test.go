package feed

// 用**真实抓取的数据**做的端到端验证。
//
// 数据来源（2026-12-10，账号 202502204 实调）：
//
//	POST https://jk.sicau.edu.cn/user/login/v1.0.0/snoLogin
//	     form: sid=f1c97a0e81c24e98adb1ebdadca0699b&loginName=202502204&password=***
//	     → {"code":"0","content":{"token":"2dda..."}}
//
//	POST https://jk.sicau.edu.cn/query/solrAct/v1.0.0/getActivityByName
//	     form: title=活动&page=1  header: x-access-token
//	     → {"code":"0","message":"成功","content":[ ...20 条... ]}
//
// 这里只用其中几条的代表性字段，避免把整份 35KB 响应塞进测试。
// 目的是锁住「真实响应形状」而不是编造形状。

import (
	"context"
	"strconv"
	"testing"
	"time"

	"nongyu-backend-plus/internal/platform/biztime"
)

// realActPage 是真实响应的**原始 JSON**（节选自 2026-12-10 实抓，
// 保留了完整字段树的形状：{code, message, content:[...]}）。
const realActPage = `{
  "code": "0",
  "message": "成功",
  "content": [
    {
      "id": "100000532",
      "title": "理学院第二届专业间篮球赛",
      "description": "理学院学生会体育部举办篮球赛。",
      "addr": "四川农业大学雅安校区三区篮球场",
      "startDate": "2018-04-16 10:00:00.0",
      "signupStartTime": "2018-04-17 08:00:00.0",
      "signupEndTime": "2018-04-19 23:30:00.0",
      "startTime": "2018-04-20 06:30:00.0",
      "endTime": "2018-04-22 18:00:00.0",
      "status": "已发学时",
      "realPeriod": "0.00"
    },
    {
      "id": "100000712",
      "title": "摄影比赛征稿",
      "description": "征集校园摄影作品。",
      "addr": "线上",
      "startDate": "2018-04-17 09:00:00.0",
      "signupStartTime": "2018-04-18 09:00:00.0",
      "signupEndTime": "2018-04-20 10:20:00.0",
      "startTime": "2018-04-20 09:50:00.0",
      "endTime": "2018-04-30 23:59:00.0",
      "status": "已发学时",
      "realPeriod": "0.50"
    }
  ]
}`

// actPage 是响应体的解析结构。
//
// **完全按实测形状定义**：
//   - 顶层是 code/message/content，**没有 data 字段**；
//   - content 是**数组**，不是对象；
//   - id 是 **string**（如 "100000532"），不是数字；
//   - 时间是 **string**，格式 "2018-04-19 23:30:00.0"。
//
// 不做「string 或 number 皆可」的兼容：实名响应只有一种形状，
// 兼容两种等于把「上游变了」这件事藏起来。
type actPage struct {
	Code    string    `json:"code"`
	Message string    `json:"message"`
	Content []actItem `json:"content"`
}

type actItem struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Addr          string `json:"addr"`
	SignupEndTime string `json:"signupEndTime"`
	StartTime     string `json:"startTime"`
	EndTime       string `json:"endTime"`
	Status        string `json:"status"`
	RealPeriod    string `json:"realPeriod"`
}

// TestRealActPageShape 验证解析器能吃下真实响应形状。
func TestRealActPageShape(t *testing.T) {
	var page actPage
	if err := jsonUnmarshal([]byte(realActPage), &page); err != nil {
		t.Fatalf("真实响应形状解析失败：%v", err)
	}
	if page.Code != "0" {
		t.Fatalf("成功响应 code 应为字符串 \"0\"，实际 %q", page.Code)
	}
	if len(page.Content) != 2 {
		t.Fatalf("content 应是数组，期望 2 条，实际 %d", len(page.Content))
	}

	first := page.Content[0]
	// id 必须是 string
	if first.ID != "100000532" {
		t.Fatalf("id 应是字符串 \"100000532\"，实际 %q", first.ID)
	}
	// 时间必须是实测格式
	if first.SignupEndTime != "2018-04-19 23:30:00.0" {
		t.Fatalf("signupEndTime 格式不对：%q", first.SignupEndTime)
	}

	// 用生产解析函数解析真实字符串
	got, ok := ParseActTime(first.SignupEndTime)
	if !ok {
		t.Fatalf("真实 signupEndTime 必须能解析：%q", first.SignupEndTime)
	}
	if got.Year() != 2018 || got.Month() != 4 || got.Day() != 19 || got.Hour() != 23 || got.Minute() != 30 {
		t.Fatalf("解析时刻不对：%v", got)
	}
}

// TestRealDataEndToEnd 用真实数据跑完整链路：构造 → 落库 → 查询 → 分层。
func TestRealDataEndToEnd(t *testing.T) {
	// 固定"现在"为 2018-04-19 23:20（第一条报名截止前 10 分钟）。
	//
	// **必须用业务时区**：这个时刻要与 ParseActTime 解析出的
	// signupEndTime（不带时区的时间串，按东八区解释）比较。
	// 用 time.Local 的话，在 UTC 的 CI 环境下会差 8 小时，
	// 「10 分钟后截止」变成「8 小时前已截止」，分层判断全错。
	now := time.Date(2018, 4, 19, 23, 20, 0, 0, biztime.Zone)

	repo := NewMemoryRepo().WithClock(func() time.Time { return now })
	svc := New(repo).WithClock(func() time.Time { return now })
	ctx := context.Background()

	var page actPage
	if err := jsonUnmarshal([]byte(realActPage), &page); err != nil {
		t.Fatalf("解析真实响应失败：%v", err)
	}

	// 按真实字段填入流
	for _, it := range page.Content {
		// 真实 id 是字符串（如 "100000532"），这里按上游语义转成 int64。
		// 用真实 id 而不是固定值：否则两条会撞 (source_type, source_id)
		// 幂等键而被合并——这个坑在写测试时真踩到过一次。
		sid, err := strconv.ParseInt(it.ID, 10, 64)
		if err != nil {
			t.Fatalf("真实 id 应是可转数字的字符串，实际 %q", it.ID)
		}

		var signupEnd *time.Time
		if ts, ok := ParseActTime(it.SignupEndTime); ok {
			signupEnd = &ts
		}
		// feed_at 用活动开始时间（真实字段 startTime）
		startAt, ok := ParseActTime(it.StartTime)
		if !ok {
			t.Fatalf("startTime 应能解析：%q", it.StartTime)
		}

		item, err := BuildItem(SourceInput{
			SourceType:  SourceSecondclassPost,
			SourceID:    sid,
			Title:       it.Title,
			Summary:     TruncateRunes(it.Description, 120),
			PublishedAt: startAt,
			StartAt:     startAt,
			SignupEndAt: signupEnd,
			BodyText:    it.Description,
			Extra: map[string]any{
				"addr":       it.Addr,
				"realPeriod": it.RealPeriod,
				"status":     it.Status,
			},
		})
		if err != nil {
			t.Fatalf("构造失败：%v", err)
		}
		if err := svc.Upsert(ctx, item); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	page2, err := svc.List(ctx, Query{}, "", 10)
	if err != nil {
		t.Fatalf("List 失败：%v", err)
	}
	if len(page2.Items) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(page2.Items))
	}

	// 第一条：报名 10 分钟后截止 → LayerHot（最活跃）
	hot := page2.Items[0]
	if hot.Title != "理学院第二届专业间篮球赛" {
		t.Fatalf("活跃的应排第一，实际 %q", hot.Title)
	}
	if l := LayerOf(hot, now); l != LayerHot {
		t.Fatalf("10 分钟后截止应为 LayerHot，实际 %v", l)
	}

	// 第二条：报名还没开始窗口（次日 10:20 截止）→ LayerNormal
	normal := page2.Items[1]
	if l := LayerOf(normal, now); l != LayerNormal {
		t.Fatalf("非临期应为 LayerNormal，实际 %v", l)
	}

	// payload 应带真实字段
	if hot.Payload == nil {
		t.Fatal("payload 不该为空")
	}
}
