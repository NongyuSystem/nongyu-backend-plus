package feed

// 源适配器：把各域的对象翻译成流条目。
//
// ## 为什么要 adapter 而不是让各域直接写 feed_items
//
// 「某个源的内容怎么变成一条流内容」是**各源自己的知识**（活动用开始时间、
// 通知用发布时间、广告用投放排期）。把这段知识放在 feed 包的 adapter 文件里，
// 好处是：
//   - 排序、分页、搜索、筛选这些**共性逻辑**只写一遍，不受源差异污染；
//   - 新增一个源（农屿活动、广告）只需加一个 adapter 函数 + 一个 spec，
//     不用碰 repo / service / handler；
//   - 各域的包不必 import feed（反过来 feed 也不必 import 它们）——
//     由装配层把域对象传进来。
//
// ## 为什么不直接 import 各域的类型
//
// feed 若 import post / announcement / secondclass，会形成
// 「横切能力的包依赖所有业务域」的倒挂，且任何业务域改动都会牵动 feed。
// 因此 adapter 接收的是**中性结构**（SourceInput），由装配层或调用方转换。

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// SourceInput 是创建一条流内容的通用输入。
//
// 各域把自己对象里「与流有关的字段」填进来，不暴露各自的完整类型。
type SourceInput struct {
	SourceType SourceType
	SourceID   int64

	Title    string
	Summary  string
	CoverURL string

	// PublishedAt 是该源自己的「发布时间」。
	// adapter 会按源类型决定它是不是 FeedAt（活动的 FeedAt 用 StartAt）。
	PublishedAt time.Time

	// StartAt 仅活动类使用：活动的开始时间，作为 FeedAt。
	StartAt time.Time

	// Pinned 仅通知类支持置顶。
	Pinned bool

	// ExpiresAt 过期时刻。
	ExpiresAt *time.Time

	// BodyText 参与搜索的正文摘录（可为空，会退化为只搜标题+摘要）。
	BodyText string

	// Extra 是源特有字段，会原样进 payload。
	Extra map[string]any

	// SignupEndAt 仅二课帖使用：报名截止时刻。
	//
	// 用它判「最活跃」（截止前 20 分钟）与「已截止过久则不展示」。
	// 由调用方从上游的 signupEndTime 字符串解析后填入；
	// 解析失败时留零值——此时该条按常规处理，不隐藏也不加速。
	SignupEndAt *time.Time
}

// BuildItem 把 SourceInput 翻译成流条目。
//
// 这里是「各源语义差异」的唯一收敛点。核心是 feed_at 的决定规则：
//
//	源             feed_at
//	─────────────  ──────────────────────
//	activity       开始时间（下月办的活动不该被昨天的帖子埋掉）
//	ad             投放排期（用 PublishedAt 承载）
//	其余           发布时间
//
// 如果不动这个归一，活动和广告在流里的位置会完全错误。
func BuildItem(in SourceInput) (*Item, error) {
	if in.SourceType == "" {
		return nil, errors.Join(ErrInvalidItem, errors.New("缺少 source_type"))
	}
	if _, ok := sourceSpecs[in.SourceType]; !ok {
		return nil, errors.Join(ErrInvalidSource, errors.New("未知来源 "+string(in.SourceType)))
	}
	// 未实现的源不允许写入：避免有人绕过 adapter 直接塞数据，
	// 让「留好接口以后做」变成「留了个后门」。
	if !in.SourceType.IsImplemented() {
		return nil, errors.Join(ErrInvalidSource,
			errors.New(string(in.SourceType)+" 尚未实现，不应写入"))
	}

	feedAt := in.PublishedAt
	if in.SourceType == SourceActivity {
		// 活动用开始时间。没给开始时间时退回发布时间，而不是报错——
		// 活动可能还没排期，但内容本身值得进流。
		if !in.StartAt.IsZero() {
			feedAt = in.StartAt
		}
	}

	// 搜索文本 = 标题 + 摘要 + 正文摘录。
	// 拼接在写入时做一次（这里），查询时只读这一列——否则每条查询都要拼。
	searchText := strings.TrimSpace(strings.Join([]string{
		in.Title, in.Summary, in.BodyText,
	}, " "))

	// 二课帖的报名截止时间要进 payload 一份（客户端展示用），
	// 同时提升到 SignupEndAt 列（判层与过滤用，见 migrations/0021）。
	extra := in.Extra
	if in.SignupEndAt != nil {
		if extra == nil {
			extra = map[string]any{}
		} else {
			// 复制一份再改：Extra 可能由调用方复用，
			// 直接改原 map 会让调用方看到被我们塞进去的字段。
			cp := make(map[string]any, len(extra)+1)
			for k, v := range extra {
				cp[k] = v
			}
			extra = cp
		}
		extra["signupEndTime"] = in.SignupEndAt.UTC().Format(time.RFC3339)
	}

	payload := []byte("{}")
	if len(extra) > 0 {
		b, err := json.Marshal(extra)
		if err != nil {
			return nil, errors.Join(ErrInvalidItem, errors.New("payload 无法序列化"))
		}
		payload = b
	}

	it := &Item{
		SourceType:  in.SourceType,
		SourceID:    in.SourceID,
		Title:       in.Title,
		Summary:     in.Summary,
		CoverURL:    in.CoverURL,
		FeedAt:      feedAt,
		Pinned:      in.Pinned,
		ExpiresAt:   in.ExpiresAt,
		SignupEndAt: in.SignupEndAt,
		SearchText:  TruncateRunes(searchText, 4000),
		Payload:     payload,
	}
	if err := it.Validate(); err != nil {
		return nil, err
	}
	return it, nil
}

// ── 针对各源的便捷构造器 ──────────────────────────────────
//
// 这些函数把「该源哪些字段有意义」固化下来，避免调用方传错。
// 例如公告支持置顶、帖子不支持——用构造器就不会传错。

// FromPost 从农屿用户帖子构造流条目。
func FromPost(id int64, title, body, coverURL, authorName string,
	publishedAt time.Time) (*Item, error) {
	return BuildItem(SourceInput{
		SourceType:  SourcePost,
		SourceID:    id,
		Title:       title,
		Summary:     firstRunes(body, 120),
		CoverURL:    coverURL,
		PublishedAt: publishedAt,
		BodyText:    body,
		Extra: map[string]any{
			"authorName": authorName,
		},
	})
}

// FromAnnouncement 从学校通知构造流条目。
//
// 通知支持置顶与过期时间——这两项是它与普通帖子的主要差异。
func FromAnnouncement(id int64, title, body string, pinned bool,
	publishedAt time.Time, expiresAt *time.Time) (*Item, error) {
	return BuildItem(SourceInput{
		SourceType:  SourceAnnouncement,
		SourceID:    id,
		Title:       title,
		Summary:     firstRunes(body, 120),
		PublishedAt: publishedAt,
		Pinned:      pinned,
		ExpiresAt:   expiresAt,
		BodyText:    body,
	})
}

// FromSecondclassPost 从二课帖子构造流条目。
//
// 注意：二课内容是**外部源**，由客户端回灌（见 secondclass 的缓存哲学）。
// 这里只负责把回灌的数据转成流条目，不做任何抓取。
//
// signupEndRaw 是上游的 signupEndTime 原始字符串。解析交给 ParseFlexibleTime：
// 上游没有固定格式（schema 只声明 string），解析失败时留 nil——
// 该条会按常规处理，不隐藏也不加速。**不猜格式、不默认过期**。
func FromSecondclassPost(id int64, title, body, coverURL string,
	publishedAt time.Time, signupEndRaw string) (*Item, error) {
	var signupEnd *time.Time
	if t, ok := ParseFlexibleTime(signupEndRaw); ok {
		signupEnd = &t
	}
	return BuildItem(SourceInput{
		SourceType:  SourceSecondclassPost,
		SourceID:    id,
		Title:       title,
		Summary:     firstRunes(body, 120),
		CoverURL:    coverURL,
		PublishedAt: publishedAt,
		BodyText:    body,
		SignupEndAt: signupEnd,
	})
}

// FromActivity 从农屿活动构造流条目。
//
// **字段结构待定**：当前只收最小必需集（标题/开始时间/地点），
// 其余字段走 Extra。将来定稿后把常用字段提升为正式参数即可，
// 不影响已写入的数据（都在 payload 里）。
func FromActivity(id int64, title, summary, coverURL string,
	startAt time.Time, location string, expiresAt *time.Time) (*Item, error) {
	return BuildItem(SourceInput{
		SourceType:  SourceActivity,
		SourceID:    id,
		Title:       title,
		Summary:     summary,
		CoverURL:    coverURL,
		PublishedAt: startAt, // 兜底用
		StartAt:     startAt,
		ExpiresAt:   expiresAt,
		Extra: map[string]any{
			"location": location,
			"startAt":  startAt.UTC().Format(time.RFC3339),
		},
	})
}

// FromAd 从广告构造流条目。
//
// **字段结构待定**：当前只收最小必需集（标题/摘要/投放时间），
// 计费方式、投放范围等走 Extra。广告的 feed_at 用投放排期。
func FromAd(id int64, title, summary, coverURL string,
	scheduleAt time.Time, advertiser string, expiresAt *time.Time) (*Item, error) {
	return BuildItem(SourceInput{
		SourceType:  SourceAd,
		SourceID:    id,
		Title:       title,
		Summary:     summary,
		CoverURL:    coverURL,
		PublishedAt: scheduleAt,
		ExpiresAt:   expiresAt,
		Extra: map[string]any{
			"advertiser": advertiser,
			"sponsored":  true,
		},
	})
}

// firstRunes 取前 n 个字符（按字符不是字节）。
func firstRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
