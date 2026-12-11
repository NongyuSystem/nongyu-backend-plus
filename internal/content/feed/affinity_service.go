package feed

// 画像的业务逻辑：冷启动计算与行为记录。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrNoAffinityRepo 表示未装配画像能力。
var ErrNoAffinityRepo = errors.New("feed: 未装配偏好存储")

// 冷启动先验：没有任何行为数据时，各类内容的初始权重。
//
// 依据（不是拍脑袋）：
//   - activity 与 secondclass_post 是「有时效、要行动」的内容，
//     用户来这个流最可能想看它们，所以权重最高；
//   - announcement 是学校通知，重要但低频；
//   - post 是用户自己发的内容，社交属性强但推荐价值低于前两者；
//   - ad 刻意最低：不做冷启动就猛推广告会立刻让用户关掉这个功能。
var coldStartPrior = map[SourceType]float64{
	SourceActivity:        1.0,
	SourceSecondclassPost: 0.9,
	SourceAnnouncement:    0.7,
	SourcePost:            0.5,
	SourceAd:              0.1,
}

// AffinityOptions 是构造画像能力的依赖。
type AffinityOptions struct {
	Repo     AffinityRepo
	Profiles ProfileProvider
	Keywords KeywordProvider
}

// WithAffinity 给 Service 装上画像能力。
//
// 用 setter 而不是塞进 New：画像依赖装配层的身份域与关键词表，
// 而那些在 feed.New 时还拿不到（与服务钩子同样的构造期顺序问题）。
func (s *Service) WithAffinity(opts AffinityOptions) *Service {
	s.affinity = opts.Repo
	s.profiles = opts.Profiles
	s.keywords = opts.Keywords
	return s
}

// HasAffinity 报告画像能力是否已装配（供装配日志与降级判断）。
func (s *Service) HasAffinity() bool { return s.affinity != nil }

// RecomputeAffinity 重算并落库一个用户的偏好。
//
// 这是**冷启动路径**：在没有点击/互动数据时，用「学院/专业 ↔ 内容关键词」
// 匹配来估计初始偏好。有行为数据后，ClickScore / EngageCount 会盖过它。
//
// 算法：
//  1. 取用户画像（学院、专业）；
//  2. 取该专业的关键词集合；
//  3. 扫最近的流内容，统计每个来源类型命中关键词的次数；
//  4. major_match 归一化后与冷启动先验相乘，得到初始偏好。
//
// ## 窗口为什么不能硬编码成「最近 30 天」
//
// 实测踩到：库里二课内容全是 2018~2020 年的历史数据（最近一条距今 2226 天），
// 用 30 天窗口统计出的命中数恒为 0，冷启动完全失效，表现为
// 「重算后所有 major_match 都是 0」。
//
// 现在的做法：window <= 0 时**不设时间下限**，扫全部内容算匹配。
// 理由：冷启动要回答的是「这个人的专业与哪些类型的内容相关」，
// 这是个**累积的静态属性**，不该被时间窗截断。
// 调用方若确实想限制窗口（例如定期重算只用近期数据），显式传正数即可。
func (s *Service) RecomputeAffinity(ctx context.Context, userID int64, window time.Duration) ([]Affinity, error) {
	if s.affinity == nil {
		return nil, ErrNoAffinityRepo
	}
	if userID <= 0 {
		return nil, errors.Join(ErrInvalidItem, errors.New("缺少 user_id"))
	}

	college, major, err := s.profileOf(ctx, userID)
	if err != nil {
		return nil, err
	}

	// 关键词：专业关键词 + 学院名本身。
	// 学院名也算一个关键词，因为活动标题常用「【计】」「信息工程学院」这类前缀。
	kws, err := s.keywordSet(ctx, major, college)
	if err != nil {
		return nil, err
	}

	// 扫流内容统计命中。window <= 0 表示不设下限（见函数注释）。
	now := s.now()
	var since time.Time
	if window > 0 {
		since = now.Add(-window)
	}
	hits, err := s.countKeywordHits(ctx, kws, since)
	if err != nil {
		return nil, err
	}

	// 归一化：用「命中最多那一类」做分母，避免绝对数字量纲失控。
	var maxHits int
	for _, n := range hits {
		if n > maxHits {
			maxHits = n
		}
	}

	all := AllSources()
	out := make([]Affinity, 0, len(all))
	for _, st := range all {
		prior := coldStartPrior[st]
		if prior == 0 {
			prior = 0.1
		}

		// major_match 归一化到 0~10 的整数区间：
		// 表里是 INT 列，直接存归一化浮点会丢精度，而 0~10 足够表达强弱。
		var normalized int
		if maxHits > 0 && hits[st] > 0 {
			normalized = int(float64(hits[st]) / float64(maxHits) * 10)
			if normalized == 0 {
				normalized = 1 // 有命中就至少 1，别让归一化把信号抹成 0
			}
		}

		// 读已有记录以保留行为数据（不能把点击分数覆盖成 0）。
		existing, gerr := s.affinity.Get(ctx, userID, st)
		if gerr != nil && !errors.Is(gerr, ErrNotFound) {
			return nil, gerr
		}

		a := Affinity{
			UserID:      userID,
			SourceType:  st,
			ClickScore:  existing.ClickScore,
			EngageCount: existing.EngageCount,
			MajorMatch:  normalized,
			LastClickAt: existing.LastClickAt,
			ComputedAt:  now,
		}
		if err := s.affinity.Upsert(ctx, a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}

	// 按 Score 降序返回，方便调用方直接用。
	sort.Slice(out, func(i, j int) bool {
		si, sj := out[i].Score(), out[j].Score()
		if si != sj {
			return si > sj
		}
		// 同分时按固定顺序，保证结果确定（否则每次排序结果抖动）。
		return out[i].SourceType < out[j].SourceType
	})
	return out, nil
}

// profileOf 取用户画像；未装配时返回空串（不报错，走纯先验）。
func (s *Service) profileOf(ctx context.Context, userID int64) (string, string, error) {
	if s.profiles == nil {
		return "", "", nil
	}
	return s.profiles.CollegeAndMajor(ctx, userID)
}

// keywordSet 合成关键词集合（专业关键词 + 学院名）。
func (s *Service) keywordSet(ctx context.Context, major, college string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(k string) {
		k = strings.TrimSpace(k)
		// 太短的关键词会误匹配（如单字「学」），至少 2 个字符。
		if len([]rune(k)) < 2 || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}

	if major != "" && s.keywords != nil {
		kws, err := s.keywords.KeywordsForMajor(ctx, major)
		if err != nil {
			return nil, err
		}
		for _, k := range kws {
			add(k.Keyword)
		}
	}
	if college != "" {
		add(college)
		// 去掉「学院」后缀再试一次：活动标题常写「信息工程」而不是全称。
		short := strings.TrimSuffix(college, "学院")
		if short != college {
			add(short)
		}
	}
	return out, nil
}

// countKeywordHits 统计各来源类型的标题命中关键词次数。
//
// since 为零值时**不设时间下限**（扫全部历史内容）。
// 这在冷启动场景是必要的：库里可能只有历史内容（见 RecomputeAffinity 注释）。
//
// ## 为什么每个关键词只查一次
//
// 原实现是「每关键词 × 每来源类型」各查一次（13 关键词 × 5 来源 = 65 次），
// 而且每次都是带 ILIKE 的列表查询。1000 人同时触发重算时，
// 65 次 × 1000 = 6.5 万次查询，足以打满数据库。
//
// `Query.Source` 留空就是「不过滤来源」，所以一次查询就能拿到所有来源的
// 命中，再按 source type 分桶计数——查询数从 65 降到 13（只与关键词数相关，
// 与来源类型数量无关）。
//
// 这也是为什么把 limit 提到 kwHitScanLimit 而不是原来的 50：
// 一次查询要覆盖所有来源的命中，样本太小会让计数失真。
func (s *Service) countKeywordHits(ctx context.Context, kws []string, since time.Time) (map[SourceType]int, error) {
	hits := map[SourceType]int{}
	if len(kws) == 0 {
		return hits, nil
	}

	for _, kw := range kws {
		page, _, err := s.repo.List(ctx, Query{
			// Source 留空 = 不过滤来源，一次拿全。
			Keyword: kw,
			From:    since,
		}, Cursor{}, kwHitScanLimit)
		if err != nil {
			return nil, err
		}
		// 按来源分桶。只统计已知来源，未知来源忽略（不影响偏好权重）。
		for _, it := range page {
			hits[it.SourceType]++
		}
	}
	return hits, nil
}

// kwHitScanLimit 是单次关键词扫描的取样上限。
//
// 调大是因为现在一次查询要覆盖全部来源（原来是按来源各查 50 条）。
// 500 条在「3000 行流内容」的规模下足够覆盖；将来内容量上去后，
// 应该改成 repo 层的 count 聚合查询而不是继续调大这个数。
const kwHitScanLimit = 500

// 行为记录：这些是「采集路径」，现在客户端还没上报，先把接口留好。

// RecordClick 记录用户点开了一条流内容。
//
// 职责：
//  1. 按内容新鲜度衰减累加 user_affinity（过旧内容 <0.05 跳过，避免污染偏好）；
//  2. 带 10 分钟防刷累加条目 click_count 并重算 hot_score；
//  3. 若来源是 SourcePost 且装配了 postClickHook，recover 保护下旁路通知帖子域。
func (s *Service) RecordClick(ctx context.Context, userID int64, itemID int64) error {
	if s.affinity == nil {
		return ErrNoAffinityRepo
	}
	it, err := s.repo.FindByID(ctx, itemID)
	if err != nil {
		return err
	}
	now := s.now()
	amount := decayFactor(now.Sub(it.FeedAt))
	if amount >= 0.05 {
		// 太旧的内容点击几乎不带信息量，避免污染偏好。
		if err := s.affinity.AddClick(ctx, userID, it.SourceType, now, amount); err != nil {
			return err
		}
	}

	dedupKey := fmt.Sprintf("feed:click:%d:%d", itemID, userID)
	if s.clickDedup == nil || s.clickDedup.AllowClick(ctx, dedupKey, 10*time.Minute) {
		if updated, ierr := s.repo.IncrementClick(ctx, itemID, now); ierr != nil {
			if s.logger != nil {
				s.logger.Warn("累加信息流点击计数失败",
					"itemId", itemID, "userId", userID, "err", ierr.Error())
			}
		} else if updated != nil {
			it = updated
		}
		if it.SourceType == SourcePost && s.postClickHook != nil {
			s.invokePostClickHook(ctx, it.SourceID, userID)
		}
	}
	return nil
}

// invokePostClickHook 在 recover 保护下调用帖子点击旁路回调，避免旁路异常拖垮主流程。
func (s *Service) invokePostClickHook(ctx context.Context, postID, userID int64) {
	defer func() {
		if r := recover(); r != nil && s.logger != nil {
			s.logger.Warn("postClickHook panic 已兜底",
				"postId", postID, "userId", userID, "panic", r)
		}
	}()
	s.postClickHook(ctx, postID, userID)
}

// RecordEngage 记录用户与一条内容发生了互动（点赞/评论/收藏）。
func (s *Service) RecordEngage(ctx context.Context, userID int64, itemID int64) error {
	if s.affinity == nil {
		return ErrNoAffinityRepo
	}
	it, err := s.repo.FindByID(ctx, itemID)
	if err != nil {
		return err
	}
	return s.affinity.AddEngage(ctx, userID, it.SourceType)
}

// ListAffinity 返回用户的偏好列表（按 Score 降序）。
func (s *Service) ListAffinity(ctx context.Context, userID int64) ([]Affinity, error) {
	if s.affinity == nil {
		return nil, ErrNoAffinityRepo
	}
	return s.affinity.ListByUser(ctx, userID)
}
