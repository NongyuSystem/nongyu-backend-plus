package feed

// 活动详情补全：列表给标题级数据，详情补全正文与报名截止。
//
// ## 为什么需要这条路径
//
// 实测（2026-12-10）列表接口 getUserSchoolActList 返回 20 条里：
//
//	description   空 20/20
//	signupEndTime 空 20/20
//	realPeriod    空 20/20
//
// 而详情接口 getActDetail 这三个字段都有值（289ms/条）。
//
// 所以列表先入流保证首屏 166ms 秒开，详情按用户点击补全。
// 补全后该条的分层排序（报名截止前 20 分钟最活跃）与全文搜索才生效。
//
// ## 关键约束：合并，不是覆盖
//
// 详情接口**不含**列表独有的字段：addr / scope / typeName / tagNames /
// allowCollegeNames 等。如果直接走 Upsert（它整体覆盖 payload），
// 补一次详情就会把列表写入的那些字段全抹掉。
//
// 因此这里必须先读出已有条目，把详情字段**合并**进原 payload，
// 再整体写回。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ActivityDetailInput 是客户端提交的一条活动详情。
//
// 只收**列表接口缺失或需要更新的字段**。不重复收 title/logo/addr——
// 那些列表已经有，重复传会让「以谁为准」变得模糊。
//
// ## 字段类型按实测（2026-12-10，getActDetail 真实响应）
//
// 注意 realPeriod 在两个接口里类型不同：
//
//	getUserSchoolActList → "0.0"   （字符串）
//	getActDetail         → 0.00    （数字）
//
// 这里用 json.Number 接收：它天然接受 JSON 数字且保留原始文本
// （0.00 不会变成 0），不需要做「字符串或数字皆可」的类型兼容。
type ActivityDetailInput struct {
	// UpstreamID 是上游活动 id。
	//
	// 详情接口的 id 是**数字**（100381522），但路径参数是字符串；
	// 用 string 接收并在 handler 里与路径比对，转换规则集中在一处。
	UpstreamID string `json:"id"`

	// Description 是活动正文。列表接口恒为空，详情才有。
	Description string `json:"description"`

	// SignupEndTime 是报名截止时刻，原样传上游字符串。
	//
	// 这是分层排序的关键字段：列表接口恒为空，
	// 所以补详情前所有二课帖都落在 layer 2（常规）。
	SignupEndTime string `json:"signupEndTime"`

	// RealPeriod 是学时分值。
	//
	// 上游详情接口给的是**数字**（0.00），用 json.Number 原样接住，
	// 再转成字符串存进 payload（与列表侧的字符串表示统一）。
	RealPeriod json.Number `json:"realPeriod"`

	// StatusName 是中文状态（可选，详情可能有更准确的值）。
	StatusName string `json:"statusName"`
}

// ErrDetailTargetNotFound 表示要补全的活动不在流里。
var ErrDetailTargetNotFound = errors.New("feed: 待补全的活动不存在")

// SubmitActivityDetail 补全一条二课活动的详情。
//
// 与 SubmitActivities 的区别：
//   - 那条是「新增或整体更新」（列表批量灌入）；
//   - 这条是「局部补全」（只更新详情才有的字段，保留列表已有字段）。
//
// 幂等：同一活动重复补详情只更新不新增。
func (s *Service) SubmitActivityDetail(ctx context.Context, in ActivityDetailInput) error {
	idStr := strings.TrimSpace(in.UpstreamID)
	if idStr == "" {
		return fmt.Errorf("%w：缺少 id", ErrInvalidActivity)
	}
	sid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || sid <= 0 {
		return fmt.Errorf("%w：id 不是正整数 %q", ErrInvalidActivity, idStr)
	}

	// ① 读已有条目。补全是「改已有」不是「新建」——
	// 活动不在流里说明列表还没灌过它，此时补详情没有意义
	// （没有标题、没有 feed_at，建不出可用条目）。
	existing, err := s.repo.FindBySource(ctx, SourceSecondclassPost, sid)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w：source_id=%d", ErrDetailTargetNotFound, sid)
		}
		return err
	}

	// ② 解析详情字段。解析失败就跳过该项，不报错——
	// 详情补全是增强，某项解析不了不该让整次补全失败。
	var signupEnd *time.Time
	if ts, ok := ParseActTime(in.SignupEndTime); ok {
		signupEnd = &ts
	}

	// ③ 合并 payload：在已有基础上加/改详情字段。
	//
	// 这是本函数最要紧的一步：直接 Upsert 会整体覆盖 payload，
	// 把 addr / scope / typeName 等列表字段全抹掉。
	merged, err := mergeDetailIntoPayload(existing.Payload, in, signupEnd)
	if err != nil {
		return err
	}

	// ④ 重建条目：保留原有标题/封面/时间，只替换需要更新的字段。
	//
	// 这里不能走 BuildItem(SourceInput{...}) 的常规路径——
	// 那会重新算 summary/search_text，而我们需要的是
	// 「用新的 description 重算摘要与搜索文本」。
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		// 详情没给正文时，保持原样（可能之前已经补过）。
		desc = ""
	}

	contact := ExtractContact(desc)
	summary := existing.Summary
	searchText := existing.SearchText
	if desc != "" {
		summary = summaryWithoutContact(desc, contact)
		// 搜索索引用脱敏正文（与 SubmitActivities 同口径，
		// 否则手机号会进索引，见 privacy.go）。
		searchText = buildSearchText(existing.Title, summary, maskContacts(desc, contact))
	}

	it := &Item{
		SourceType:  SourceSecondclassPost,
		SourceID:    sid,
		Title:       existing.Title,
		Summary:     summary,
		CoverURL:    existing.CoverURL,
		FeedAt:      existing.FeedAt,
		Pinned:      existing.Pinned,
		ExpiresAt:   existing.ExpiresAt,
		SignupEndAt: existing.SignupEndAt,
		SearchText:  searchText,
		Payload:     merged,
	}
	// 报名截止：详情给了就用详情的，没给保留原值。
	if signupEnd != nil {
		it.SignupEndAt = signupEnd
	}

	if err := it.Validate(); err != nil {
		return fmt.Errorf("%w：%v", ErrInvalidActivity, err)
	}
	return s.repo.Upsert(ctx, it)
}

// mergeDetailIntoPayload 把详情字段合并进已有 payload。
//
// 语义：**只加/改详情相关的键**，其余键原样保留。
// 这样列表写入的 addr / scope / typeName / tagNames 不会被抹掉。
func mergeDetailIntoPayload(existing []byte, in ActivityDetailInput, signupEnd *time.Time) ([]byte, error) {
	merged := map[string]any{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &merged); err != nil {
			// 原 payload 损坏时从空 map 重建，而不是让补全失败——
			// 详情字段本身是完整的，丢掉旧 payload 好过丢掉整条内容。
			merged = map[string]any{}
		}
	}

	// 详情才有的字段：有值才写，避免用空值覆盖已有的好数据。
	if v := strings.TrimSpace(in.RealPeriod.String()); v != "" {
		merged["realPeriod"] = v
	}
	if v := strings.TrimSpace(in.StatusName); v != "" {
		merged["statusName"] = v
	}
	if signupEnd != nil {
		merged["signupEndTime"] = signupEnd.UTC().Format(time.RFC3339)
	}

	// 标记「已补详情」：让消费方（客户端/排障）能区分
	// 「详情补过但没有正文」与「从没补过详情」。
	merged["detailLoaded"] = true

	b, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("feed: payload 序列化失败：%w", err)
	}
	return b, nil
}

// buildSearchText 按统一口径拼搜索文本。
//
// 与 BuildItem 里的拼接保持一致（标题 + 摘要 + 正文），
// 抽出来是为了让「补详情」和「首次入库」用同一套规则，
// 否则同一条内容在补详情前后会被搜到不同的结果。
func buildSearchText(title, summary, body string) string {
	return TruncateRunes(strings.TrimSpace(strings.Join([]string{
		title, summary, body,
	}, " ")), 4000)
}
