package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school"
)

// EOL 的 CAS SSO 换票常量。
//
// 背景（2026-12-28 真账号实测）：
//   - EOL 与本教务同属统一身份认证，但会话是独立的 ASP.NET 会话；
//   - 只拿 WebVPN 网关票去请求「编码后的 EOL 地址」会 302 到 EOL /Login →
//     /LoginCAS → auth.sicau.edu.cn 的 CAS SPA，纯 HTTP 客户端（OkHttp）不会执行 SPA
//     的 JS，于是永远拿不到课程页；
//   - 浏览器里之所以能进，是 CAS SPA 先调 /api/v1/cas/login?appid=<EOL> 换出 ST，
//     再带 ticket=<st>:<userId>&userId=<userId> 回投 EOL 的 /LoginCAS，拿到
//     ASP.NET_SessionId / SicauEOLStudent 两个会话 Cookie。
//
// 这里在服务端把同一套流程复刻一遍：
//  1. 带网关票请求「经 WebVPN 编码的 auth 接口」换 EOL 的 ST（网关会话已登录，
//     CAS 直接认人，不需要用户再输密码，也不需要后端保存 tgt）；
//  2. 带 ticket=<st>:<userId> 直连 https://eol.sicau.edu.cn/LoginCAS 拿 EOL 会话 Cookie；
//  3. 配方把 EOL 会话 Cookie + 直连 EOL 地址下发给客户端执行。
//
// 安全边界：
//   - 网关票 / ST / 会话 Cookie 只在本文件内流动，绝不写日志或错误文本；
//   - 出站仍走 platform.HTTPDoer（白名单 + 不跟随重定向 + 超时/体积上限）。
const (
	// eolAppID 是 EOL 在统一身份认证平台上的应用标识（从 EOL /LoginCAS 的
	// 302 跳转里实测得到：/sso/login?appid=...）。
	eolAppID = "e8e0c375-ccb3-420f-ba3f-c6ffb4b912f3"

	// eolOrigin / eolLoginPath / eolCoursesPath / eolTasksPath 均为 EOL 直连地址。
	// 实测 eol.sicau.edu.cn 校内外均可直连，且拿到 EOL 会话 Cookie 后直连即可取数。
	eolOrigin    = "https://eol.sicau.edu.cn"
	eolLoginPath = "/LoginCAS"

	// eolMaxBodyBytes 是换票/登录响应的读取上限（正常仅几百字节到 1KB）。
	eolMaxBodyBytes = 64 << 10

	// eolVerifyPath 用于验证刚拿到手的会话 Cookie 是否真的能取到课程页。
	eolVerifyPath = "/Students/Default.cshtml"

	// eolUserAgent 必须与客户端 RecipeFetcher 的浏览器 UA 一致：学校网关对
	// 非浏览器 UA 会偶发导向登录页（见 RecipeFetcher 注释，2026-11-19 实测）。
	eolUserAgent = "Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/120 Mobile Safari/537.36"
)

// EOLSessionWarmer 用网关票换出 EOL 会话 Cookie。
//
// 返回的 Cookie 会放进配方 steps[].cookies 交给客户端；调用方（Service.Recipes）
// 据此把配方切成「直连 EOL + EOL 会话 Cookie」形态。
type EOLSessionWarmer func(ctx context.Context, gatewayTicket string) ([]Cookie, error)

// NewEOLSessionWarmer 构造默认实现。
//
// decrypt 由装配层注入 schoolauth.DecryptYWTB，避免 tasks 包直接依赖 schoolauth
// （tasks 是业务域，只该关心「怎么换 EOL 会话」，不该绑死 CAS 解密实现）。
func NewEOLSessionWarmer(doer platform.HTTPDoer, decrypt func(requestID, data string) ([]byte, error)) EOLSessionWarmer {
	return func(ctx context.Context, gatewayTicket string) ([]Cookie, error) {
		if doer == nil || decrypt == nil {
			return nil, errors.New("tasks: EOL 会话预热缺少出站或解密能力")
		}
		ticket := strings.TrimSpace(gatewayTicket)
		if ticket == "" {
			return nil, errors.New("tasks: 网关票为空，无法预热 EOL 会话")
		}

		// ① 带网关票请求编码后的 auth 接口换 ST。
		authDirect := "https://auth.sicau.edu.cn/api/v1/cas/login?appid=" + url.QueryEscape(eolAppID)
		authAddr, err := school.Encode(authDirect)
		if err != nil {
			return nil, fmt.Errorf("tasks: 编码 auth 地址失败：%w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, authAddr, nil)
		if err != nil {
			return nil, fmt.Errorf("tasks: 构造换票请求失败：%w", err)
		}
		req.Header.Set("Cookie", gatewayTicketCookieName+"="+ticket)
		req.Header.Set("User-Agent", eolUserAgent)
		req.Header.Set("Accept", "application/json, text/plain, */*")

		resp, err := doer.Do(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("tasks: EOL 换票请求失败：%w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, eolMaxBodyBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("tasks: 读取 EOL 换票响应失败：%w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("tasks: EOL 换票 HTTP %d", resp.StatusCode)
		}

		var env struct {
			RequestID string `json:"requestId"`
			Code      int    `json:"code"`
			Msg       string `json:"msg"`
			Data      string `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("tasks: 解析 EOL 换票响应失败：%w", err)
		}
		if env.Code != http.StatusOK || env.Data == "" {
			return nil, fmt.Errorf("tasks: EOL 换票被拒（code=%d %s）", env.Code, env.Msg)
		}
		plain, err := decrypt(env.RequestID, env.Data)
		if err != nil {
			return nil, fmt.Errorf("tasks: 解密 EOL 换票结果失败：%w", err)
		}
		var issued struct {
			ST    string `json:"st"`
			Users []struct {
				ID json.RawMessage `json:"id"`
			} `json:"users"`
		}
		if err := json.Unmarshal(plain, &issued); err != nil {
			return nil, fmt.Errorf("tasks: 解析 EOL 换票明文失败：%w", err)
		}
		userID := ""
		if len(issued.Users) > 0 {
			userID = strings.Trim(string(issued.Users[0].ID), `"`)
		}
		if strings.TrimSpace(issued.ST) == "" || userID == "" {
			return nil, errors.New("tasks: EOL 换票结果缺少 st 或用户 id")
		}

		// ② 回投 EOL /LoginCAS：ticket=<st>:<userId>&userId=<userId>（与 CAS SPA 的
		// 跳转逻辑一致）。EOL 校验成功后 302 到 /Students 并下发会话 Cookie。
		loginURL := eolOrigin + eolLoginPath + "?ticket=" + url.QueryEscape(issued.ST+":"+userID) +
			"&userId=" + url.QueryEscape(userID)
		loginReq, err := http.NewRequestWithContext(ctx, http.MethodGet, loginURL, nil)
		if err != nil {
			return nil, fmt.Errorf("tasks: 构造 EOL 登录请求失败：%w", err)
		}
		loginReq.Header.Set("User-Agent", eolUserAgent)
		loginReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		loginResp, err := doer.Do(ctx, loginReq)
		if err != nil {
			return nil, fmt.Errorf("tasks: EOL 登录请求失败：%w", err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(loginResp.Body, eolMaxBodyBytes))
		_ = loginResp.Body.Close()
		if loginResp.StatusCode >= 400 {
			return nil, fmt.Errorf("tasks: EOL 登录 HTTP %d", loginResp.StatusCode)
		}
		cookies := cookiesFrom(loginResp.Cookies())
		if len(cookies) == 0 {
			return nil, errors.New("tasks: EOL 登录成功但未下发会话 Cookie")
		}

		// ③ 验证会话确实可取到课程页（拿到 200 且正文含课程页特征，而不是又跳登录）。
		if err := verifyEOLSession(ctx, doer, cookies); err != nil {
			return nil, err
		}
		return cookies, nil
	}
}

// cookiesFrom 过滤空 cookie，并转成发给客户端的形态。
func cookiesFrom(cs []*http.Cookie) []Cookie {
	out := make([]Cookie, 0, len(cs))
	seen := make(map[string]bool, len(cs))
	for _, c := range cs {
		if c == nil || c.Name == "" || c.Value == "" {
			continue
		}
		if seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		out = append(out, Cookie{Name: c.Name, Value: c.Value})
	}
	return out
}

// verifyEOLSession 用 EOL 会话 Cookie 请求课程页，确认会话可用。
func verifyEOLSession(ctx context.Context, doer platform.HTTPDoer, cookies []Cookie) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eolOrigin+eolVerifyPath, nil)
	if err != nil {
		return fmt.Errorf("tasks: 构造 EOL 会话校验请求失败：%w", err)
	}
	req.Header.Set("Cookie", cookieHeader(cookies))
	req.Header.Set("User-Agent", eolUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	resp, err := doer.Do(ctx, req)
	if err != nil {
		return fmt.Errorf("tasks: EOL 会话校验请求失败：%w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, eolMaxBodyBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("tasks: 读取 EOL 会话校验响应失败：%w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tasks: EOL 会话校验 HTTP %d", resp.StatusCode)
	}
	// 课程页必有指向 ClassTasks 的链接；没有说明又被导回登录/空壳页。
	if !strings.Contains(strings.ToLower(string(body)), "classtasks") {
		return errors.New("tasks: EOL 会话校验未看到课程页内容")
	}
	return nil
}

func cookieHeader(cs []Cookie) string {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		if c.Name == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// eolWarmTimeout 是单次预热的兜底预算（两次外呼 + 校验，远小于 10s 单请求超时之和）。
const eolWarmTimeout = 30 * time.Second
