package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// eolStubDoer 记录请求并按顺序返回响应。
type eolStubDoer struct {
	reqs []*http.Request
	do   func(req *http.Request) (*http.Response, error)
}

func (s *eolStubDoer) Do(_ context.Context, req *http.Request) (*http.Response, error) {
	s.reqs = append(s.reqs, req)
	return s.do(req)
}

func respWith(status int, body string, cookies ...string) *http.Response {
	h := make(http.Header)
	for _, c := range cookies {
		h.Add("Set-Cookie", c)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestEOLSessionWarmer_Success(t *testing.T) {
	doer := &eolStubDoer{}
	doer.do = func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.String(), "/api/v1/cas/login"):
			if !strings.HasPrefix(req.URL.String(), "https://webvpn.sicau.edu.cn/https/") {
				t.Errorf("换票请求应走 WebVPN 编码地址，实际 %s", req.URL.String())
			}
			if got := req.URL.Query().Get("appid"); got != eolAppID {
				t.Errorf("appid 应为 %s，实际 %s", eolAppID, got)
			}
			if c := req.Header.Get("Cookie"); c != gatewayTicketCookieName+"=gw-ticket" {
				t.Errorf("换票请求应带网关票 cookie，实际 %q", c)
			}
			body, _ := json.Marshal(map[string]any{
				"requestId": "rid-1", "code": 200, "msg": "登录成功", "data": "cipher",
			})
			return respWith(200, string(body)), nil
		case strings.Contains(req.URL.Path, "/LoginCAS"):
			q := req.URL.Query()
			if got := q.Get("ticket"); got != "ST-xyz:201888" {
				t.Errorf("ticket 应为 ST-xyz:201888，实际 %q", got)
			}
			if got := q.Get("userId"); got != "201888" {
				t.Errorf("userId 应为 201888，实际 %q", got)
			}
			return respWith(302, "",
				"ASP.NET_SessionId=asp-1; path=/; HttpOnly",
				"SicauEOLStudent=eol-2; path=/",
			), nil
		case req.URL.Path == "/Students/Default.cshtml":
			c := req.Header.Get("Cookie")
			if !strings.Contains(c, "ASP.NET_SessionId=asp-1") || !strings.Contains(c, "SicauEOLStudent=eol-2") {
				t.Errorf("校验请求应带 EOL 会话 cookie，实际 %q", c)
			}
			return respWith(200, `<a href="/Students/ClassTasks?classid=1">课程</a>`), nil
		default:
			t.Fatalf("未预期的请求：%s", req.URL.String())
			return nil, nil
		}
	}
	decrypt := func(requestID, data string) ([]byte, error) {
		if requestID != "rid-1" || data != "cipher" {
			t.Errorf("解密入参不符：%q %q", requestID, data)
		}
		return []byte(`{"st":"ST-xyz","users":[{"id":201888}]}`), nil
	}

	cookies, err := NewEOLSessionWarmer(doer, decrypt)(context.Background(), "gw-ticket")
	if err != nil {
		t.Fatalf("预热失败：%v", err)
	}
	if len(cookies) != 2 {
		t.Fatalf("应返回 2 个 EOL cookie，实际 %v", cookies)
	}
	if cookies[0].Name != "ASP.NET_SessionId" || cookies[0].Value != "asp-1" {
		t.Errorf("cookie[0] 不符：%v", cookies[0])
	}
	if cookies[1].Name != "SicauEOLStudent" || cookies[1].Value != "eol-2" {
		t.Errorf("cookie[1] 不符：%v", cookies[1])
	}
	if len(doer.reqs) != 3 {
		t.Fatalf("应发 3 次出站（换票/登录/校验），实际 %d", len(doer.reqs))
	}
}

func TestEOLSessionWarmer_RejectsWhenNoCookies(t *testing.T) {
	doer := &eolStubDoer{}
	doer.do = func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "/api/v1/cas/login") {
			return respWith(200, `{"requestId":"r","code":200,"msg":"ok","data":"d"}`), nil
		}
		return respWith(302, ""), nil
	}
	decrypt := func(string, string) ([]byte, error) {
		return []byte(`{"st":"s","users":[{"id":"1"}]}`), nil
	}
	if _, err := NewEOLSessionWarmer(doer, decrypt)(context.Background(), "t"); err == nil {
		t.Fatal("EOL 未下发 cookie 时应报错")
	}
}

func TestEOLSessionWarmer_RejectsVerifyLoginShell(t *testing.T) {
	doer := &eolStubDoer{}
	doer.do = func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "/api/v1/cas/login") {
			return respWith(200, `{"requestId":"r","code":200,"msg":"ok","data":"d"}`), nil
		}
		if strings.Contains(req.URL.Path, "/LoginCAS") {
			return respWith(302, "", "ASP.NET_SessionId=a; path=/"), nil
		}
		return respWith(200, `<title>登录</title>`), nil
	}
	decrypt := func(string, string) ([]byte, error) {
		return []byte(`{"st":"s","users":[{"id":"1"}]}`), nil
	}
	if _, err := NewEOLSessionWarmer(doer, decrypt)(context.Background(), "t"); err == nil {
		t.Fatal("校验页不含课程内容时应报错")
	}
}

func TestEOLSessionWarmer_ExchangeError(t *testing.T) {
	doer := &eolStubDoer{do: func(*http.Request) (*http.Response, error) {
		return respWith(200, `{"requestId":"r","code":500,"msg":"验证码错误","data":""}`), nil
	}}
	decrypt := func(string, string) ([]byte, error) { return nil, errors.New("不应调用") }
	if _, err := NewEOLSessionWarmer(doer, nil)(context.Background(), "t"); err == nil {
		t.Fatal("缺解密函数应报错")
	}
	if _, err := NewEOLSessionWarmer(doer, decrypt)(context.Background(), "t"); err == nil {
		t.Fatal("换票 code!=200 应报错")
	}
}

// TestRecipesUsesWarmedEOLSession 验证预热成功后配方改发直连 EOL 地址 + EOL cookie。
func TestRecipesUsesWarmedEOLSession(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "gw-ticket"})
	svc.WithEOLSessionWarmer(func(_ context.Context, ticket string) ([]Cookie, error) {
		if ticket != "gw-ticket" {
			t.Errorf("预热应收到网关票 gw-ticket，实际 %q", ticket)
		}
		return []Cookie{
			{Name: "ASP.NET_SessionId", Value: "asp-1"},
			{Name: "SicauEOLStudent", Value: "eol-2"},
		}, nil
	})

	resp, err := svc.Recipes(context.Background(), 1, "2026-2027-1")
	if err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}
	if resp.Mode != "direct" {
		t.Fatalf("预热成功后 mode 应为 direct，实际 %q", resp.Mode)
	}
	s1, s2 := resp.Steps[0], resp.Steps[1]
	if s1.Address != eolOrigin+eolCoursesPath {
		t.Errorf("step1 应直连 EOL 课程页，实际 %q", s1.Address)
	}
	if s2.AddressTemplate != eolOrigin+eolTasksPath+"?classid={classId}" {
		t.Errorf("step2 应直连 EOL 任务页模板，实际 %q", s2.AddressTemplate)
	}
	for i, s := range resp.Steps {
		if len(s.Cookies) != 2 || s.Cookies[0].Name != "ASP.NET_SessionId" {
			t.Errorf("step%d 应带 EOL 会话 cookie，实际 %+v", i+1, s.Cookies)
		}
		for _, c := range s.Cookies {
			if c.Name == gatewayTicketCookieName {
				t.Errorf("step%d 不应再下发网关票", i+1)
			}
		}
	}
}

// TestRecipesFallsBackWhenWarmerFails 验证预热失败时退回旧的编码地址 + 网关票。
func TestRecipesFallsBackWhenWarmerFails(t *testing.T) {
	svc, _, _ := newTestService(t)
	svc.WithTicketProvider(&fakeTickets{ticket: "gw-ticket"})
	svc.WithEOLSessionWarmer(func(context.Context, string) ([]Cookie, error) {
		return nil, errors.New("sso failed")
	})

	resp, err := svc.Recipes(context.Background(), 1, "2026-2027-1")
	if err != nil {
		t.Fatalf("Recipes 失败：%v", err)
	}
	if resp.Mode != "vpn" {
		t.Fatalf("预热失败应退回 vpn 模式，实际 %q", resp.Mode)
	}
	if !strings.Contains(resp.Steps[0].Address, "/https/77726476706e69737468656265737421") {
		t.Errorf("step1 应仍为编码地址，实际 %q", resp.Steps[0].Address)
	}
	if len(resp.Steps[0].Cookies) != 1 || resp.Steps[0].Cookies[0].Name != gatewayTicketCookieName {
		t.Errorf("step1 应退回网关票 cookie，实际 %+v", resp.Steps[0].Cookies)
	}
}
