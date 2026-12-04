package sites

import (
	"context"
	"errors"
	"fmt"
)

// Options 是构造 Service 的依赖。
type Options struct {
	Repo Repo
}

// Service 是校内网站清单的业务逻辑，不感知 HTTP。
type Service struct {
	repo Repo
}

func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("sites: Options.Repo 必填")
	}
	return &Service{repo: opts.Repo}
}

// List 返回 App 侧站点清单（仅启用）。
func (s *Service) List(ctx context.Context) ([]SiteView, error) {
	rows, err := s.repo.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("sites: 读取清单失败：%w", err)
	}
	out := make([]SiteView, 0, len(rows))
	for _, r := range rows {
		out = append(out, SiteView{
			ID: r.ID, Name: r.Name, URL: r.URL, Description: r.Description,
		})
	}
	return out, nil
}

// WebVPN 判定某站点在当前网络位置下是否需要 WebVPN。
//
// 判定完全由请求头决定，与站点自身无关：校内直连就不需要，校外（含未声明）
// 就需要——这与 jiaowu 域「离校后必须经网关」的口径一致。
func (s *Service) WebVPN(ctx context.Context, id int64, header string) (WebVPNStatus, error) {
	if _, err := s.repo.Get(ctx, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return WebVPNStatus{}, ErrNotFound
		}
		return WebVPNStatus{}, err
	}
	mode := AccessModeOf(header)
	return WebVPNStatus{SiteID: id, NeedWebVPN: mode == "vpn", Mode: mode}, nil
}

// CookieGuide 返回某站点的 cookie 获取指引（**只有步骤，没有任何 cookie 值**）。
func (s *Service) CookieGuide(ctx context.Context, id int64) (CookieGuide, error) {
	if _, err := s.repo.Get(ctx, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return CookieGuide{}, ErrNotFound
		}
		return CookieGuide{}, err
	}
	steps, err := s.repo.GetSteps(ctx, id)
	if err != nil {
		return CookieGuide{}, fmt.Errorf("sites: 读取 cookie 步骤失败：%w", err)
	}
	if steps == nil {
		steps = []CookieStep{}
	}
	return CookieGuide{SiteID: id, Steps: steps}, nil
}

// ── 管理端写入（含校验）──────────────────────────────────────

// CreateInput 是新增站点的入参。
type CreateInput struct {
	Name        string
	URL         string
	Description string
	SortOrder   int
	Enabled     bool
	Steps       []CookieStep
}

// validateSite 校验站点的公共字段（写入与更新共用，避免两处口径漂移）。
func validateSite(name, rawURL string, steps []CookieStep) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ValidateSiteURL(rawURL); err != nil {
		return err
	}
	return ValidateCookieSteps(steps)
}

// Create 新增站点并写入步骤。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Site, error) {
	if err := validateSite(in.Name, in.URL, in.Steps); err != nil {
		return nil, err
	}
	site := &Site{
		Name: in.Name, URL: in.URL, Description: in.Description,
		SortOrder: in.SortOrder, Enabled: in.Enabled,
	}
	if err := s.repo.Create(ctx, site); err != nil {
		return nil, err
	}
	if err := s.repo.SetSteps(ctx, site.ID, in.Steps); err != nil {
		return nil, err
	}
	return site, nil
}

// Update 更新站点；不在的字段按零值处理（管理端整段提交）。
func (s *Service) Update(ctx context.Context, id int64, in CreateInput) (*Site, error) {
	if err := validateSite(in.Name, in.URL, in.Steps); err != nil {
		return nil, err
	}
	cur, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	cur.Name = in.Name
	cur.URL = in.URL
	cur.Description = in.Description
	cur.SortOrder = in.SortOrder
	cur.Enabled = in.Enabled
	if err := s.repo.Update(ctx, &cur); err != nil {
		return nil, err
	}
	if err := s.repo.SetSteps(ctx, id, in.Steps); err != nil {
		return nil, err
	}
	return &cur, nil
}

// Delete 删除站点。
func (s *Service) Delete(ctx context.Context, id int64) error {
	return s.repo.Delete(ctx, id)
}

// AdminList 返回全部站点（含停用）。
func (s *Service) AdminList(ctx context.Context) ([]Site, error) {
	return s.repo.All(ctx)
}
