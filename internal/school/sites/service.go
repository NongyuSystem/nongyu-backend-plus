package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"nongyu-backend-plus/internal/platform"
)

// Cache 是 cookie 缓存的最小接缝（避免绑死 RedisCache 具体实现）。
type Cache interface {
	GetOrLoad(ctx context.Context, key string, loader platform.Loader) ([]byte, error)
}

// Options 是构造 Service 的依赖。
type Options struct {
	Repo    Repo
	Fetcher *CookieFetcher
	Cache   Cache           // 可为 nil：不缓存，每次现取
	Cipher  platform.Cipher // 可为 nil：缓存明文（仅本地开发）
	Clock   platform.Clock  // 可为 nil：用真实时钟算 TTL
}

// Service 是校内网站清单的业务逻辑，不感知 HTTP。
type Service struct {
	repo    Repo
	fetcher *CookieFetcher
	cache   Cache
	cipher  platform.Cipher
	clock   platform.Clock
}

func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("sites: Options.Repo 必填")
	}
	clock := opts.Clock
	if clock == nil {
		clock = platform.NewRealClock()
	}
	return &Service{repo: opts.Repo, fetcher: opts.Fetcher, cache: opts.Cache, cipher: opts.Cipher, clock: clock}
}

// List 返回 App 侧站点清单（仅启用）。
func (s *Service) List(ctx context.Context) ([]SiteView, error) {
	rows, err := s.repo.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("sites: 读取清单失败：%w", err)
	}
	out := make([]SiteView, 0, len(rows))
	for _, r := range rows {
		out = append(out, SiteView{ID: r.ID, Name: r.Name, URL: r.URL, Description: r.Description})
	}
	return out, nil
}

// Cookies 返回某站点的 cookie：缓存未命中则按库里的请求链路跑一遍，缓存结果。
//
// 缓存键含 userID + siteID + mode：不同用户、不同网络位置拿到的 cookie 不同，
// 绝不能共用（共用等于把 A 的教务会话给 B 用）。
func (s *Service) Cookies(ctx context.Context, userID string, id int64, header string) (CookieResponse, error) {
	// 确认站点存在（不存在返回 ErrNotFound），具体信息本端点用不到。
	if _, err := s.repo.Get(ctx, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return CookieResponse{}, ErrNotFound
		}
		return CookieResponse{}, err
	}
	mode := AccessModeOf(header)
	resp := CookieResponse{SiteID: id, Mode: mode, Cookies: []IssuedCookie{}}

	steps, err := s.repo.GetSteps(ctx, id)
	if err != nil {
		return CookieResponse{}, fmt.Errorf("sites: 读取请求链路失败：%w", err)
	}
	if len(steps) == 0 {
		// 没有链路：正常态，客户端按无 cookie 方式加载。
		return resp, nil
	}
	if s.fetcher == nil {
		return resp, nil // 未配置出站能力：同样降级为空 cookies
	}

	load := func(ctx context.Context) ([]byte, bool, error) {
		cookies, ferr := s.fetcher.Fetch(ctx, steps)
		if ferr != nil {
			return nil, false, ferr
		}
		payload, jerr := json.Marshal(cookies)
		if jerr != nil {
			return nil, false, jerr
		}
		if s.cipher != nil {
			sealed, cerr := s.cipher.Seal(payload)
			if cerr != nil {
				return nil, false, cerr
			}
			payload = sealed
		}
		return payload, true, nil
	}

	var payload []byte
	if s.cache != nil {
		key := fmt.Sprintf("sites:cookies:%s:%d:%s", userID, id, mode)
		payload, err = s.cache.GetOrLoad(ctx, key, load)
	} else {
		payload, _, err = load(ctx)
	}
	if err != nil {
		return CookieResponse{}, err
	}
	if len(payload) == 0 {
		return resp, nil
	}
	if s.cipher != nil {
		opened, oerr := s.cipher.Open(payload)
		if oerr != nil {
			return CookieResponse{}, fmt.Errorf("sites: 解密封存的 cookie 失败：%w", oerr)
		}
		payload = opened
	}
	var cookies []IssuedCookie
	if err := json.Unmarshal(payload, &cookies); err != nil {
		return CookieResponse{}, fmt.Errorf("sites: 解析缓存的 cookie 失败：%w", err)
	}
	if cookies == nil {
		cookies = []IssuedCookie{}
	}
	resp.Cookies = cookies
	resp.Available = len(cookies) > 0
	return resp, nil
}

// ── 管理端写入 ───────────────────────────────────────────────

// SaveInput 是新增/更新站点的入参。
type SaveInput struct {
	Name        string
	URL         string
	Description string
	SortOrder   int
	Enabled     bool
	Steps       []Step
}

func validateSite(name, rawURL string, steps []Step) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ValidateSiteURL(rawURL); err != nil {
		return err
	}
	return ValidateSteps(steps)
}

func (s *Service) Create(ctx context.Context, in SaveInput) (*Site, error) {
	if err := validateSite(in.Name, in.URL, in.Steps); err != nil {
		return nil, err
	}
	site := &Site{Name: in.Name, URL: in.URL, Description: in.Description, SortOrder: in.SortOrder, Enabled: in.Enabled}
	if err := s.repo.Create(ctx, site); err != nil {
		return nil, err
	}
	if err := s.repo.SetSteps(ctx, site.ID, in.Steps); err != nil {
		return nil, err
	}
	return site, nil
}

func (s *Service) Update(ctx context.Context, id int64, in SaveInput) (*Site, error) {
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

func (s *Service) Delete(ctx context.Context, id int64) error { return s.repo.Delete(ctx, id) }

func (s *Service) AdminList(ctx context.Context) ([]Site, error) { return s.repo.All(ctx) }

// AdminSiteView 是管理端列表的一站：站点字段 + 已配置的请求链路。
//
// 客户端要提供完整的 steps 编辑器，必须能「读出原值再编辑」，
// 所以管理端列表要把 steps 一起下发（App 侧的 /school/sites 仍然只给纯站点数据）。
type AdminSiteView struct {
	Site
	Steps []Step `json:"steps"`
}

// AdminListWithSteps 返回管理端列表，每个站点带上它的请求链路。
func (s *Service) AdminListWithSteps(ctx context.Context) ([]AdminSiteView, error) {
	sites, err := s.repo.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AdminSiteView, 0, len(sites))
	for _, site := range sites {
		steps, err := s.repo.GetSteps(ctx, site.ID)
		if err != nil {
			return nil, fmt.Errorf("sites: 读取站点 %d 的请求链路失败：%w", site.ID, err)
		}
		if steps == nil {
			steps = []Step{}
		}
		out = append(out, AdminSiteView{Site: site, Steps: steps})
	}
	return out, nil
}
