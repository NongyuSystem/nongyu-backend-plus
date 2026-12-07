// Package sites 是「校内网站清单」业务域。
//
// 它回答客户端「关于学校网站」的两件事：
//   - 有哪些校内网站（GET /school/sites，客户端据此直接展示清单）；
//   - 某个网站要带哪些 cookie（GET /school/sites/:id/cookies，后端按库里存的
//     请求链路跑一遍拿 cookie 并缓存，客户端无感）。
//
// 为什么单独成域而不是塞进 jiaowu：jiaowu 只回答「教务那一个站怎么取数」，
// 这里是一张**可运营的站点目录**（十几个站、每站一条可配置的请求链路），
// 两者的数据形状、写入方、生命周期都不同。
//
// 三条不变的边界（改前先读）：
//  1. **清单是纯站点数据**：只有 id / name / url / description；cookie 走独立端点；
//  2. **cookie 值不入库、不进代码**：只缓存（Redis，密文），库里存的是「怎么拿」
//     的请求链路（步骤），不是凭证本身；
//  3. **所有出站请求必须过 HTTPDoer 闸口**：目标必须是校内 https 域名，
//     不能把这个接口变成开放代理。
//
// 本文件只放纯类型与纯判定，不碰 HTTP / SQL。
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

	// MaxSteps 是单个站点允许配置的最多请求步骤。
	MaxSteps = 20

	// CookieCacheTTL 是拿到的 cookie 的默认缓存窗口。
	//
	// 取一个保守值：教务会话 cookie 是会话级的，学校未公布空闲超时；
	// 缓存太久会拿到死 cookie，太短则每次都跑链路。缓存命中失败时客户端
	// 拿到的旧 cookie 会被学校侧拒绝，不会造成越权，只是多一次无效加载。
	CookieCacheTTL = 30 * 60 // 秒
)

// Site 是一条校内网站记录。
type Site struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	SortOrder   int    `json:"sortOrder"`
	Enabled     bool   `json:"enabled"`
}

// Step 是请求链路中的一步：后端按序执行，收集每步的 Set-Cookie。
//
// 字段语义：
//   - Method：GET / POST，空值按 GET；
//   - URL：本步请求地址，必须是校内 https；
//   - Headers：额外请求头（如 Content-Type）；
//   - Body：请求体（POST 用）；
//   - CookieFrom：从上一步响应里要提取并带入本步的 cookie 名（为空表示不带）。
type Step struct {
	Method     string            `json:"method"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	CookieFrom string            `json:"cookieFrom,omitempty"`
}

// SiteView 是 App 侧清单里的一站（客户端 SchoolSiteCatalog 按 name/url 解析）。
type SiteView struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
}

// IssuedCookie 是下发给客户端的一枚 cookie。
type IssuedCookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CookieResponse 是 cookie 端点的响应。
//
// Available=false 表示该站点没有配置请求链路（或链路跑不起来）：客户端应
// 直接用无 cookie 方式加载网页，而不是把这个当成错误。
type CookieResponse struct {
	SiteID    int64          `json:"siteId"`
	Mode      string         `json:"mode"` // direct / vpn
	Available bool           `json:"available"`
	Cookies   []IssuedCookie `json:"cookies"`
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

// ValidateSteps 校验请求链路：条数、方法与 url。
func ValidateSteps(steps []Step) error {
	if len(steps) > MaxSteps {
		return apperr.Errorf(apperr.CodeValidationFailed, "请求步骤不能超过 %d 条", MaxSteps)
	}
	for i, s := range steps {
		if s.Method != "" && s.Method != httpMethodGet && s.Method != httpMethodPost {
			return apperr.Errorf(apperr.CodeValidationFailed, "第 %d 步的 method 只能是 GET/POST", i+1)
		}
		if err := ValidateSiteURL(s.URL); err != nil {
			return apperr.Errorf(apperr.CodeValidationFailed, "第 %d 步的 url 不合法：%v", i+1, err)
		}
	}
	return nil
}

// AccessModeOf 把网络位置头翻译成 direct / vpn。
// 与 jiaowu.AccessModeFromHeader 取值一致：能识别就用它，否则回落 vpn。
func AccessModeOf(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "direct", "campus", "intranet", "1", "true":
		return "direct"
	case "vpn", "webvpn", "0", "false":
		return "vpn"
	default:
		return "vpn"
	}
}

const (
	httpMethodGet  = "GET"
	httpMethodPost = "POST"
)
