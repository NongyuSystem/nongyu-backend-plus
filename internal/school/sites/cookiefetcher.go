package sites

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"nongyu-backend-plus/internal/platform"
)

// CookieFetcher 按库里存的请求链路跑一遍，拿到该站点的 cookie。
//
// 三条硬约束（与全仓出站口径一致）：
//  1. 所有请求必须过注入的 HTTPDoer（白名单 / 超时 / 302 策略由它强制）；
//  2. 一步一步串行：后一步要用到前一步下发的 cookie（cookieFrom）；
//  3. 每步的 Set-Cookie 都收进 jar，最终汇总去重下发。
type CookieFetcher struct {
	doer platform.HTTPDoer
}

func NewCookieFetcher(doer platform.HTTPDoer) *CookieFetcher {
	return &CookieFetcher{doer: doer}
}

// Fetch 按 steps 跑链路，返回收集到的 cookie（可能为空——链路没下发 cookie 是正常态）。
func (f *CookieFetcher) Fetch(ctx context.Context, steps []Step) ([]IssuedCookie, error) {
	if len(steps) == 0 {
		return []IssuedCookie{}, nil
	}
	if f.doer == nil {
		return nil, fmt.Errorf("sites: 出站能力未配置，无法执行 cookie 链路")
	}

	// jar 按 name 去重，后一步覆盖前一步（与浏览器 cookie 语义一致）。
	jar := make(map[string]string, 8)
	for i, step := range steps {
		method := strings.ToUpper(strings.TrimSpace(step.Method))
		if method == "" {
			method = http.MethodGet
		}
		var body io.Reader
		if step.Body != "" {
			body = strings.NewReader(step.Body)
		}
		req, err := http.NewRequestWithContext(ctx, method, step.URL, body)
		if err != nil {
			return nil, fmt.Errorf("sites: 第 %d 步构造请求失败：%w", i+1, err)
		}
		for k, v := range step.Headers {
			req.Header.Set(k, v)
		}
		// 把前面收集到的指定 cookie 带进本步请求。
		if step.CookieFrom != "" {
			if v, ok := jar[step.CookieFrom]; ok {
				req.AddCookie(&http.Cookie{Name: step.CookieFrom, Value: v})
			}
		}
		resp, err := f.doer.Do(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("sites: 第 %d 步请求失败：%w", i+1, err)
		}
		// 收集本步下发的 cookie（闸口在真实实现里保留 Set-Cookie）。
		for _, c := range resp.Cookies() {
			if c.Name != "" {
				jar[c.Name] = c.Value
			}
		}
		// 响应体必须读完并关闭，否则连接不释放（链路本身不解析 body）。
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}

	out := make([]IssuedCookie, 0, len(jar))
	for name, value := range jar {
		out = append(out, IssuedCookie{Name: name, Value: value})
	}
	return out, nil
}
