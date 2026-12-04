// Package sites 是「校内网站清单」业务域。
//
// 它回答客户端「关于学校网站」的三件事：
//   - 有哪些校内网站（GET /school/sites，客户端据此直接展示清单）；
//   - 某个网站需要带哪些 cookie（GET /school/sites/:id/cookies）；
//   - 当前网络位置下，某个网站是否需要走 WebVPN（GET /school/sites/:id/webvpn）。
//
// 为什么单独成域而不是塞进 jiaowu：jiaowu 只回答「教务那一个站怎么取数」，
// 这里是一张**可运营的站点目录**（十几个站、可增删），两者的数据形状、
// 写入方、生命周期都不同。混在一起会让 jiaowu 的取数配方被一堆纯展示字段污染。
//
// 三条不变的边界（改前先读）：
//  1. **清单是纯站点数据**：只有 id / name / url / description；
//     cookie 与 WebVPN 通过独立端点按需取，不混进清单；
//  2. **只下发说明与名称，绝不下发活凭证**：cookie 端点给的是「去哪里、
//     怎么拿」的指引与 cookie 名，不是 cookie 值；能读出的活凭证等于可冒用；
//  3. **URL 必须是校内域名**：https + *.sicau.edu.cn，避免这个接口变成开放代理的地址源。
//
// 本文件只放纯类型与纯判定，不碰 HTTP / SQL，便于纯单测覆盖。
package sites

import (
	"net/url"
	"strings"

	"nongyu-backend-plus/internal/apperr"
)

const (
	// BasePath 是 App 侧只读端点前缀。
	BasePath = "/school/sites"

	// AdminBasePath 是管理端 CRUD 前缀。
	AdminBasePath = "/admin/school/sites"

	// HeaderCampusNetwork 与 jiaowu 域同名同语义：
	// direct/campus/1/true 表示校内直连；vpn/0/false 或缺失表示校外。
	HeaderCampusNetwork = "X-Nongyu-Campus-Network"

	// MaxCookieSteps 是单个站点允许配置的最多获取步骤。
	MaxCookieSteps = 20
)

// Site 是一条校内网站记录。
type Site struct {
	ID          int64
	Name        string
	URL         string
	Description string
	SortOrder   int
	Enabled     bool
}

// CookieStep 是「如何拿到某站点 cookie」的一步指引。
//
// 注意这里没有 cookie 值：只有「去哪个 URL、做什么」。真正拿 cookie 是客户端
// 在自己的 WebView 里完成的事，后端不下发、也不代理活凭证。
type CookieStep struct {
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	Note  string `json:"note,omitempty"`
}

// SiteView 是 App 侧清单里的一站（客户端 SchoolSiteCatalog 按 name/url 解析）。
type SiteView struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
}

// WebVPNStatus 是某站点在当前网络位置下是否需要 WebVPN。
type WebVPNStatus struct {
	SiteID     int64  `json:"siteId"`
	NeedWebVPN bool   `json:"needWebVpn"`
	Mode       string `json:"mode"` // direct / vpn，与 jiaowu.AccessMode 取值一致
}

// CookieGuide 是某站点的 cookie 获取指引，不含任何凭证值。
type CookieGuide struct {
	SiteID int64        `json:"siteId"`
	Steps  []CookieStep `json:"steps"`
}

// ValidateName 校验网站名：非空、不超长。
func ValidateName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "name 不能为空")
	}
	if len([]rune(name)) > 64 {
		return apperr.Errorf(apperr.CodeValidationFailed, "name 不能超过 64 字")
	}
	return nil
}

// ValidateSiteURL 校验站点地址：必须是 https，且 host 是 *.sicau.edu.cn。
//
// 复用校内域名的既有口径（cas.SiteProfiles 的 8 个站都在此后缀下）。
// 刻意不白名单到具体 host 列表：运营要加一个新校内站（如新建的学院站）
// 不该要求一次发版；后缀约束已足够挡住「把清单当开放代理地址源」。
func ValidateSiteURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "url 不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return apperr.Errorf(apperr.CodeValidationFailed, "url 不合法：%v", err)
	}
	if u.Scheme != "https" {
		return apperr.Errorf(apperr.CodeValidationFailed, "url 必须是 https，得到 %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host != "sicau.edu.cn" && !strings.HasSuffix(host, ".sicau.edu.cn") {
		return apperr.Errorf(apperr.CodeValidationFailed, "url 必须是校内域名（*.sicau.edu.cn），得到 %q", host)
	}
	return nil
}

// ValidateCookieSteps 校验步骤列表：条数上限、标题非空、可选 url 仍是校内 https。
func ValidateCookieSteps(steps []CookieStep) error {
	if len(steps) > MaxCookieSteps {
		return apperr.Errorf(apperr.CodeValidationFailed, "cookie 步骤不能超过 %d 条", MaxCookieSteps)
	}
	for i, s := range steps {
		if strings.TrimSpace(s.Title) == "" {
			return apperr.Errorf(apperr.CodeValidationFailed, "第 %d 步的 title 不能为空", i+1)
		}
		if strings.TrimSpace(s.URL) != "" {
			if err := ValidateSiteURL(s.URL); err != nil {
				return apperr.Errorf(apperr.CodeValidationFailed, "第 %d 步的 url 不合法：%v", i+1, err)
			}
		}
	}
	return nil
}

// AccessModeOf 把网络位置头翻译成 direct / vpn。
//
// 与 jiaowu.AccessModeFromHeader 取值完全一致：能识别就用它，否则回落 vpn。
// 逻辑在本域复制一份而不是 import jiaowu：业务域之间不互相 import，
// 且这段判定只有 6 个字面量，复制比建立跨域依赖更划算。
func AccessModeOf(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "direct", "campus", "intranet", "1", "true":
		return "direct"
	case "vpn", "webvpn", "0", "false":
		return "vpn"
	default:
		return "vpn" // 回落校外：离校后必须经网关是常见情形
	}
}
