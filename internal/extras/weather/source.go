package weather

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"nongyu-backend-plus/internal/platform"
)

// 中国天气网实况接口。带 Referer 才能拿到数据（实测 2026-12-01）。
const (
	defaultAPIBase = "https://d1.weather.com.cn/sk_2d"
	weatherReferer = "http://www.weather.com.cn/"
)

// Source 是天气实况的数据源。抽成接口便于测试时喂假响应。
type Source interface {
	// Fetch 拉取指定城市 ID 的实况，返回原始 dataSK 响应体。
	Fetch(ctx context.Context, cityID string) (string, error)
}

// HTTPSource 通过 platform.HTTPDoer 访问中国天气网。
//
// 业务域不直接用 http.DefaultClient——出站白名单/超时/302 拦截都在 Doer 里，
// 直接发请求会绕过全系统唯一的出站闸口（ADR-0001）。
type HTTPSource struct {
	doer    platform.HTTPDoer
	apiBase string
}

// NewHTTPSource 构造数据源。apiBase 为空时用默认地址。
func NewHTTPSource(doer platform.HTTPDoer, apiBase string) *HTTPSource {
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	return &HTTPSource{doer: doer, apiBase: apiBase}
}

// Fetch 实现 Source。
func (s *HTTPSource) Fetch(ctx context.Context, cityID string) (string, error) {
	if s.doer == nil {
		return "", fmt.Errorf("weather: HTTPDoer 未注入")
	}
	url := fmt.Sprintf("%s/%s.html", s.apiBase, cityID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("weather: 构造请求失败：%w", err)
	}
	// 关键（2026-12-01 实测）：Referer 与 User-Agent 必须都带——
	// 只带 Referer 不带 UA → 403 openresty；两者都带 → 200 + var dataSK={...}。
	req.Header.Set("Referer", weatherReferer)
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := s.doer.Do(ctx, req)
	if err != nil {
		return "", fmt.Errorf("weather: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("weather: 上游返回 %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("weather: 读取响应失败：%w", err)
	}
	return string(body), nil
}
