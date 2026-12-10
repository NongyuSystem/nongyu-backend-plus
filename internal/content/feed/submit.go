package feed

// 二课帖的回灌入口（客户端抓完、后端只做入库）。
//
// ## 为什么是「客户端回灌」而不是后端抓
//
// 仓内既有决策（docs/tech/决策-二课范围切分与OutOfScope.md:89）：
// PU 的 x-access-token 由客户端在 i川农 WebView 登录后获得，后端不代持凭据、
// 不用账密登录。因此后端只接收客户端**已解析好**的数据并入库。
//
// ## 为什么收结构化字段而不是原始 JSON
//
// 客户端提交的是「活动」的语义字段（id/title/时间/地点），不是上游原始响应体。
// 理由：
//   - 上游响应形状会变（实测就变了：路径多 user/ 前缀、时间格式带 .0），
//     把原始体塞给后端意味着「解析规则」也要跟着上游漂移散落在后端；
//   - 解析规则属于客户端侧（它已经在做取数），后端只做**入库与分层**。
//
// 代价是客户端要做字段映射。这是有意的分工：谁抓谁解析。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 回灌相关错误。
var (
	// ErrInvalidActivity 表示客户端提交的活动字段不合法。
	ErrInvalidActivity = errors.New("feed: 活动数据非法")
	// ErrTooManyActivities 单次提交条数超限。
	ErrTooManyActivities = errors.New("feed: 单次提交活动过多")
)

// maxActivitiesPerSubmit 是单次回灌上限。
//
// 二课 actList 单页固定 20 条（实测），这里留足余量同时挡住滥用。
const maxActivitiesPerSubmit = 200

// ActivityInput 是客户端提交的一条二课活动。
//
// 字段与实测的上游 actList 一一对应，**类型按实测定死**：
//   - upstreamID 是 string（上游 `id` 就是字符串，如 "100000532"）；
//   - 时间原样传上游字符串（如 "2018-04-19 23:30:00.0"），由后端用
//     ParseActTime 统一解析——这样「格式」这件事只有一个权威实现。
type ActivityInput struct {
	// UpstreamID 是上游 `id` 字段原值（字符串）。
	//
	// 不在客户端转 int64：转换规则（能否转、溢出怎么办）
	// 属于领域知识，应由后端统一决定。
	UpstreamID string `json:"id"`

	Title       string `json:"title"`
	Description string `json:"description"`
	CoverURL    string `json:"logo"`
	Addr        string `json:"addr"`

	// 时间字段：原样传上游字符串，后端统一解析。
	SignupEndTime string `json:"signupEndTime"`
	StartTime     string `json:"startTime"`
	EndTime       string `json:"endTime"`

	// RealPeriod 是学时分值，上游也是字符串（如 "0.50"）。
	RealPeriod string `json:"realPeriod"`
	Status     string `json:"status"`
}

// SubmitActivitiesResult 是回灌结果。
type SubmitActivitiesResult struct {
	// Accepted 成功入库条数。
	Accepted int `json:"accepted"`
	// Skipped 因字段不合法被跳过的条数。
	//
	// **不整体失败**：单条脏数据不该让整批回灌失败——
	// 否则客户端会反复重传同一批，永远卡在那一条上。
	Skipped int `json:"skipped"`
	// Reasons 记前若干条跳过原因，便于客户端排查。
	Reasons []string `json:"reasons,omitempty"`
}

// SubmitActivities 把客户端解析好的二课活动批量入流。
//
// 幂等：同一 upstream id 重复提交只更新不新增（按 (source,id) upsert）。
func (s *Service) SubmitActivities(ctx context.Context, in []ActivityInput) (SubmitActivitiesResult, error) {
	var res SubmitActivitiesResult

	if len(in) == 0 {
		return res, nil
	}
	if len(in) > maxActivitiesPerSubmit {
		return res, fmt.Errorf("%w：%d > %d",
			ErrTooManyActivities, len(in), maxActivitiesPerSubmit)
	}

	for _, a := range in {
		if err := s.submitOneActivity(ctx, a, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// submitOneActivity 处理单条：校验 → 转换 → 入库。
//
// 校验失败时**记 skipped 并继续**，不中断整批。
// 返回 error 只用于真正的存储层故障。
func (s *Service) submitOneActivity(ctx context.Context, a ActivityInput, res *SubmitActivitiesResult) error {
	skip := func(reason string) error {
		res.Skipped++
		// 只保留前 5 条原因，避免脏数据把响应撑爆。
		if len(res.Reasons) < 5 {
			res.Reasons = append(res.Reasons, reason)
		}
		return nil
	}

	idStr := strings.TrimSpace(a.UpstreamID)
	if idStr == "" {
		return skip("缺少 id")
	}
	// 上游 id 是数字字符串（实测 "100000532"）。
	// 非数字则无法转成我们的主键，跳过而不是猜。
	sid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || sid <= 0 {
		return skip("id 不是正整数：" + idStr)
	}

	title := strings.TrimSpace(a.Title)
	if title == "" {
		return skip(fmt.Sprintf("id=%s 缺少 title", idStr))
	}

	// 时间：用统一的 ParseActTime。解析失败不跳过——活动仍值得进流，
	// 只是不参与「临期加速 / 过期隐藏」的判定。
	startAt, startOK := ParseActTime(a.StartTime)
	if !startOK {
		// feed_at 需要时间；没有开始时间就无法排序，只能跳过。
		return skip(fmt.Sprintf("id=%s 的 startTime 无法解析：%q", idStr, a.StartTime))
	}

	var signupEnd *time.Time
	if ts, ok := ParseActTime(a.SignupEndTime); ok {
		signupEnd = &ts
	}

	// 活动结束时间作为 ExpiresAt：结束后不再出现在流里。
	var expiresAt *time.Time
	if ts, ok := ParseActTime(a.EndTime); ok {
		expiresAt = &ts
	}

	extra := map[string]any{}
	if v := strings.TrimSpace(a.Addr); v != "" {
		extra["addr"] = v
	}
	if v := strings.TrimSpace(a.RealPeriod); v != "" {
		extra["realPeriod"] = v
	}
	if v := strings.TrimSpace(a.Status); v != "" {
		extra["status"] = v
	}

	it, err := BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    sid,
		Title:       title,
		Summary:     firstRunes(a.Description, 120),
		CoverURL:    strings.TrimSpace(a.CoverURL),
		PublishedAt: startAt,
		StartAt:     startAt,
		ExpiresAt:   expiresAt,
		BodyText:    a.Description,
		SignupEndAt: signupEnd,
		Extra:       extra,
	})
	if err != nil {
		// BuildItem 的校验失败也算脏数据，跳过而不是整批失败。
		return skip(fmt.Sprintf("id=%s 构造失败：%v", idStr, err))
	}

	if err := s.repo.Upsert(ctx, it); err != nil {
		// 存储层故障：这是真故障，向上返回。
		return fmt.Errorf("feed: 写入 id=%s 失败：%w", idStr, err)
	}
	res.Accepted++
	return nil
}
