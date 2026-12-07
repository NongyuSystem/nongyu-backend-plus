package about

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"nongyu-backend-plus/internal/apperr"
)

// Options 是构造 Service 的依赖。
type Options struct {
	// Repo 必填。
	Repo Repo
}

// Service 是「关于农屿」的业务逻辑。不感知 HTTP、不直接碰 SQL。
type Service struct {
	repo Repo
}

// New 构造 Service。
func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("about: Options.Repo 必填")
	}
	return &Service{repo: opts.Repo}
}

// ---------- 版本历史 ----------

// History 返回按大版本分组的历史。
//
// currentVersionCode 由调用方（handler）从发布域现取，用来标出「当前版本」。
// 允许为 0：没有任何已发布版本时，所有条目都不标 current。
//
// 分组与排序全部在 Go 里做而不是 SQL：条目量级是「几十条」，SQL 里写
// 窗口函数只让读的人多一次心算；而在 Go 里排序，内存实现与 PG 实现天然
// 走同一段代码，不会出现两套实现的排序口径分叉。
func (s *Service) History(ctx context.Context, currentVersionCode int64) ([]HistoryGroup, error) {
	rows, err := s.repo.HistoryItems(ctx)
	if err != nil {
		return nil, fmt.Errorf("about: 读取版本历史失败：%w", err)
	}
	return GroupHistory(rows, currentVersionCode), nil
}

// GroupHistory 把扁平的条目按大版本分组（纯函数，可单测）。
//
// 排序规则：
//   - 组之间按 (MajorSort 倒序, MajorTitle 升序)：大版本号大的在前，
//     「v0.5」排在「v0.0」前面；MajorSort 相同按标题稳定排序；
//   - 组内按 VersionCode 倒序：**新版本必须在前**，因为当前版本标记
//     跟着 versionCode 走，若人工权重能把它压到第二条，「历史」页顶上
//     显示的就不是用户手上这一版；SortOrder 只在 VersionCode 相同时
//     （例如同一次发版拆成多条记录）作为人工微调；
//   - 组的 ReleasedAt 取组内最新一条的发布时间（与组内展示顺序同一口径）。
func GroupHistory(rows []HistoryRecord, currentVersionCode int64) []HistoryGroup {
	if len(rows) == 0 {
		return []HistoryGroup{}
	}

	// 先按「新在前」排一次，组内顺序就由它决定；组顺序再单独排。
	sorted := make([]HistoryRecord, len(rows))
	copy(sorted, rows)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].MajorSort != sorted[j].MajorSort {
			return sorted[i].MajorSort > sorted[j].MajorSort
		}
		if sorted[i].MajorTitle != sorted[j].MajorTitle {
			return sorted[i].MajorTitle < sorted[j].MajorTitle
		}
		if sorted[i].VersionCode != sorted[j].VersionCode {
			return sorted[i].VersionCode > sorted[j].VersionCode
		}
		return sorted[i].SortOrder > sorted[j].SortOrder
	})

	groups := make([]HistoryGroup, 0, 4)
	index := map[string]int{}
	for _, r := range sorted {
		title := strings.TrimSpace(r.MajorTitle)
		if title == "" {
			// 没填大版本名的条目归到「其他」而不是丢弃：丢数据比归错组更糟。
			title = "其他"
		}
		pos, ok := index[title]
		if !ok {
			groups = append(groups, HistoryGroup{
				MajorTitle: title,
				Summary:    r.Summary,
				Items:      []HistoryItem{},
			})
			pos = len(groups) - 1
			index[title] = pos
		}
		g := &groups[pos]
		if g.Summary == "" && r.Summary != "" {
			g.Summary = r.Summary
		}
		notes := r.Notes
		if notes == nil {
			notes = []string{}
		}
		g.Items = append(g.Items, HistoryItem{
			VersionCode: r.VersionCode,
			VersionName: r.VersionName,
			Title:       r.Title,
			Notes:       notes,
			ReleasedAt:  r.ReleasedAt,
			Current:     currentVersionCode != 0 && r.VersionCode == currentVersionCode,
		})
		// ReleasedAt 取「字符串比较下最大」的那条：本仓的发布日期统一是
		// RFC3339 或 YYYY-MM-DD，两者在字符串序上都与时间序一致；
		// 解析成 time.Time 反而要处理两种格式的失败分支，得不偿失。
		if r.ReleasedAt > g.ReleasedAt {
			g.ReleasedAt = r.ReleasedAt
		}
	}
	return groups
}

// ---------- 荣誉 ----------

// Honors 返回全部荣誉。
func (s *Service) Honors(ctx context.Context) ([]Honor, error) {
	rows, err := s.repo.Honors(ctx)
	if err != nil {
		return nil, fmt.Errorf("about: 读取荣誉失败：%w", err)
	}
	if rows == nil {
		return []Honor{}, nil
	}
	return rows, nil
}

// ---------- 开发人员 ----------

// Contributors 返回全部开发人员，已按分组权重排好序。
func (s *Service) Contributors(ctx context.Context) ([]Contributor, error) {
	rows, err := s.repo.Contributors(ctx)
	if err != nil {
		return nil, fmt.Errorf("about: 读取开发人员失败：%w", err)
	}
	if rows == nil {
		return []Contributor{}, nil
	}
	// 仓储已按 (分组优先级, 排序权重) 排过；这里再稳排一次，让内存实现
	// 与 PG 实现在「分组字符串未知」时也有确定的顺序，而不是各排各的。
	sort.SliceStable(rows, func(i, j int) bool {
		gi, gj := GroupOrder(rows[i].Group), GroupOrder(rows[j].Group)
		if gi != gj {
			return gi < gj
		}
		if rows[i].SortOrder != rows[j].SortOrder {
			return rows[i].SortOrder < rows[j].SortOrder
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

// ---------- 协议条款 ----------

// Agreements 返回全部条款：必需在前、可选在后。
func (s *Service) Agreements(ctx context.Context) ([]Agreement, error) {
	rows, err := s.repo.Agreements(ctx)
	if err != nil {
		return nil, fmt.Errorf("about: 读取协议条款失败：%w", err)
	}
	if rows == nil {
		return []Agreement{}, nil
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ri := rows[i].Kind == AgreementKindRequired
		rj := rows[j].Kind == AgreementKindRequired
		if ri != rj {
			return ri
		}
		return false
	})
	return rows, nil
}

// ---------- 管理端写入 ----------

// CreateHistoryItem 校验并写入一条历史条目。
func (s *Service) CreateHistoryItem(ctx context.Context, r *HistoryRecord) error {
	if strings.TrimSpace(r.MajorTitle) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "majorTitle 不能为空")
	}
	if strings.TrimSpace(r.VersionName) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "versionName 不能为空")
	}
	if r.VersionCode < 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "versionCode 不能为负，得到 %d", r.VersionCode)
	}
	return s.repo.CreateHistoryItem(ctx, r)
}

// CreateHonor 校验并写入一条荣誉。
func (s *Service) CreateHonor(ctx context.Context, h *Honor) error {
	if strings.TrimSpace(h.Title) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "title 不能为空")
	}
	return s.repo.CreateHonor(ctx, h)
}

// CreateContributor 校验并写入一名开发人员。
func (s *Service) CreateContributor(ctx context.Context, p *Contributor) error {
	if strings.TrimSpace(p.Name) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "name 不能为空")
	}
	if err := ValidateGroup(p.Group); err != nil {
		return err
	}
	return s.repo.CreateContributor(ctx, p)
}

// UpsertAgreement 校验并按 key 幂等写入条款。
func (s *Service) UpsertAgreement(ctx context.Context, a *Agreement) error {
	if err := ValidateAgreementKey(a.Key); err != nil {
		return err
	}
	if strings.TrimSpace(a.Title) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "title 不能为空")
	}
	if err := ValidateAgreementKind(a.Kind); err != nil {
		return err
	}
	if strings.TrimSpace(a.Version) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "version 不能为空（条款改版时要递增）")
	}
	return s.repo.UpsertAgreement(ctx, a)
}

// ── 管理端删除 ───────────────────────────────────────────────

// UpdateHistoryItem 更新一条历史记录（含校验）。
func (s *Service) UpdateHistoryItem(ctx context.Context, id int64, r *HistoryRecord) error {
	if strings.TrimSpace(r.MajorTitle) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "majorTitle 不能为空")
	}
	if strings.TrimSpace(r.VersionName) == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "versionName 不能为空")
	}
	if r.VersionCode < 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "versionCode 不能为负")
	}
	r.ID = id
	return s.repo.UpdateHistoryItem(ctx, r)
}

// UpdateHonor 更新一条荣誉（含校验）。
//
// 返回更新后的完整记录（含实际生效的 sortOrder），供管理端回显。
func (s *Service) UpdateHonor(ctx context.Context, id int64, h *Honor) (*Honor, error) {
	if strings.TrimSpace(h.Title) == "" {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "title 不能为空")
	}
	h.ID = id
	if err := s.repo.UpdateHonor(ctx, h); err != nil {
		return nil, err
	}
	return h, nil
}

// UpdateContributor 更新一名人员（含校验）。返回更新后的完整记录。
func (s *Service) UpdateContributor(ctx context.Context, id int64, p *Contributor) (*Contributor, error) {
	if strings.TrimSpace(p.Name) == "" {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "name 不能为空")
	}
	if err := ValidateGroup(p.Group); err != nil {
		return nil, err
	}
	p.ID = id
	if err := s.repo.UpdateContributor(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// HonorsRaw 返回全部荣誉的原始记录（含 SortOrder），供管理端读取现有排序。
//
// 与 Honors 的区别仅在「给谁看」：Honors 的返回会直接序列化给 App，
// 而 SortOrder 是 json:"-"，所以 App 侧读不到排序权重；
// 管理端必须能读到，否则编辑时只能传 0，等于被迫清空排序。
func (s *Service) HonorsRaw(ctx context.Context) ([]Honor, error) { return s.repo.Honors(ctx) }

// ContributorsRaw 同上。
func (s *Service) ContributorsRaw(ctx context.Context) ([]Contributor, error) {
	return s.repo.Contributors(ctx)
}

// DeleteHistoryItem 删除一条历史记录。
func (s *Service) DeleteHistoryItem(ctx context.Context, id int64) error {
	return s.repo.DeleteHistoryItem(ctx, id)
}

// DeleteHonor 删除一条荣誉。
func (s *Service) DeleteHonor(ctx context.Context, id int64) error {
	return s.repo.DeleteHonor(ctx, id)
}

// DeleteContributor 删除一名人员。
func (s *Service) DeleteContributor(ctx context.Context, id int64) error {
	return s.repo.DeleteContributor(ctx, id)
}
