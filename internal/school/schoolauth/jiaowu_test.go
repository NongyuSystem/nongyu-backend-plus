package schoolauth_test

import (
	"context"
	"net/http"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/schoolauth"
	"strings"
	"testing"
	"time"
)

// TestIssueSessionCookies_ReturnsASPSESSIONIDAndDoesNotFetchCoursePage
// 只建会话、不抓课表页，且不把 go-admin-tgt 交出去。
func TestIssueSessionCookies_ReturnsASPSESSIONIDAndDoesNotFetchCoursePage(t *testing.T) {
	ticketData := encryptForTest(t, "ticket-req-issue", `{"st":"ST:FAKE-TICKET","tgt":"201690:TGT:new"}`)
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: ticketData},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "https://jiaowu.sicau.edu.cn/web/web/web/index.asp",
			headers: map[string]string{
				"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/",
			},
		},
		"/web/web/web/index.asp": {body: "ok"},
	}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	now := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)
	mgr, err := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:  newMemTGTStore(),
		Cipher: platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source: src,
		Clock:  platform.NewMockClock(now),
	})
	if err != nil {
		t.Fatalf("NewTGTManager: %v", err)
	}
	if err := mgr.Save(context.Background(), "42", schoolauth.TGTBundle{
		TGT:          "201690:TGT:stored",
		CookieHeader: "go-admin-tgt=201690:TGT:stored",
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	src.WithTGT(mgr)

	cookies, err := src.IssueSessionCookies(context.Background(), "42")
	if err != nil {
		t.Fatalf("IssueSessionCookies: %v", err)
	}
	if len(cookies) != 1 || cookies[0].Name != "ASPSESSIONIDabc" || cookies[0].Value != "xyz" {
		t.Fatalf("cookies = %+v", cookies)
	}
	for _, c := range cookies {
		if c.Name == "go-admin-tgt" {
			t.Fatal("不应把 tgt 下发给客户端")
		}
	}
	for _, req := range d.requests {
		if strings.Contains(req.path, "kbbanji.asp") {
			t.Fatalf("建会话不应抓课表页，实际请求了 %s", req.path)
		}
	}
}

// 换票与抓取都要有正确请求形状。
func TestJiaowuSource_ExchangeAndFetch(t *testing.T) {

	ticketData := encryptForTest(t, "ticket-req-1", `{"st":"ST:FAKE-TICKET","callbackUrl":"https://jiaowu.sicau.edu.cn/cb"}`)

	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: ticketData},

		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "https://jiaowu.sicau.edu.cn/xuesheng/dangan/banji/bjiben.asp",
			headers:  map[string]string{"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/"},
		},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}

	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}

	acc, err := src.FetchAcademic(context.Background(), schoolauth.Credential{
		RawCookie: "go-admin-tgt=TGT-VALUE",
	})
	if err != nil {
		t.Fatalf("FetchAcademic: %v", err)
	}
	if acc.Major != "数据科学与大数据技术" {
		t.Fatalf("专业不符：%q", acc.Major)
	}
	if acc.ClassName != "大数据202503" {
		t.Fatalf("班级不符：%q", acc.ClassName)
	}
	if acc.Grade != "2025" {
		t.Fatalf("年级不符：%q", acc.Grade)
	}

	if len(d.requests) < 2 {
		t.Fatalf("至少应有换票与抓取两次请求，实际 %d", len(d.requests))
	}

	ex := d.requests[0]
	if ex.path != "/api/v1/cas/login" {
		t.Fatalf("首次请求应为换票接口，实际 %s", ex.path)
	}
	if !strings.Contains(ex.rawURL, "appid="+schoolauth.JiaowuAppID) {
		t.Fatalf("换票必须带教务 appid，实际 %s", ex.rawURL)
	}
	if !strings.Contains(ex.cookie, "go-admin-tgt=") {
		t.Fatalf("换票必须带 go-admin-tgt，实际 %q", ex.cookie)
	}

	last := d.requests[len(d.requests)-1]
	if last.path != "/xuesheng/dangan/banji/bjiben.asp" {
		t.Fatalf("末次请求应为学籍页，实际 %s", last.path)
	}
	if !strings.Contains(last.cookie, "ASPSESSIONID") {
		t.Fatalf("抓取必须带教务会话 cookie，实际 %q", last.cookie)
	}
}

// 缺 go-admin-tgt 时直接拒绝，不发请求。
func TestJiaowuSource_RequiresGoAdminTgt(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	_, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "laravel_session=x"})
	if err == nil {
		t.Fatal("缺 go-admin-tgt 应报错")
	}
	if len(d.requests) != 0 {
		t.Fatalf("缺凭据时不应发请求，实际发了 %d 次", len(d.requests))
	}
}

// 换票业务码非 200 → 失败。
func TestJiaowuSource_TicketExchangeFailed(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: `{"requestId":"r","code":401,"msg":"未登录","data":""}`},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	_, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=x"})
	if err == nil {
		t.Fatal("换票失败应报错")
	}
}

// 真实跳转链是 3 跳：caslogin.asp → check_cas.asp?sign=.. → note.asp → index1.asp
// 必须跟到最终 200 页，不能跳一次就当作成功。
func TestJiaowuSource_FollowsMultiHopToFinalPage(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: encryptForTest(t, "req-3hop", `{"st":"ST:FAKE"}`)},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "https://jiaowu.sicau.edu.cn/jiaoshi/bangong/check_cas.asp?sign=abc",
		},
		"/jiaoshi/bangong/check_cas.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/note.asp",

			headers: map[string]string{"Set-Cookie": "ASPSESSIONIDxyz=abc; Path=/"},
		},
		"/jiaoshi/bangong/main/note.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/index1.asp",
		},
		"/jiaoshi/bangong/main/index1.asp":  {body: `<html>首页</html>`},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}

	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	acc, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=T"})
	if err != nil {
		t.Fatalf("FetchAcademic: %v", err)
	}
	if acc.Major == "" {
		t.Fatal("三跳之后应取到学籍")
	}
	// 应该真的走过 check_cas 与 note.asp
	var sawCheckCas, sawNote, sawIndex bool
	for _, r := range d.requests {
		switch r.path {
		case "/jiaoshi/bangong/check_cas.asp":
			sawCheckCas = true
		case "/jiaoshi/bangong/main/note.asp":
			sawNote = true
		case "/jiaoshi/bangong/main/index1.asp":
			sawIndex = true
		}
	}
	if !sawCheckCas || !sawNote || !sawIndex {
		t.Fatalf("应跟随全部三跳，实际 checkCas=%v note=%v index=%v", sawCheckCas, sawNote, sawIndex)
	}
}

// 相对 Location 也要能跟随（真实链路里 note.asp 用的是相对路径）。
func TestJiaowuSource_FollowsRelativeRedirect(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: encryptForTest(t, "req-rel", `{"st":"ST:FAKE"}`)},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/index1.asp",
			headers:  map[string]string{"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/"},
		},
		"/jiaoshi/bangong/main/index1.asp":  {body: `<html>首页</html>`},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	if _, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=T"}); err != nil {
		t.Fatalf("相对跳转应能跟随：%v", err)
	}
}

// 换票响应里**直接带 tgt**，应能取出来（可用于后续换票，避免二次登录）。
func TestJiaowuSource_ExposesTGTFromTicketResponse(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {
			body: encryptForTest(t, "req-tgt", `{"st":"ST:FAKE","tgt":"201690:TGT:abc123"}`),
		},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/index1.asp",
			headers:  map[string]string{"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/"},
		},
		"/jiaoshi/bangong/main/index1.asp":  {body: `<html>首页</html>`},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	raw, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=T"})
	if err != nil {
		t.Fatalf("FetchAcademic: %v", err)
	}

	if raw.RefreshedTGT != "201690:TGT:abc123" {
		t.Fatalf("应带回新 tgt，实际 %q", raw.RefreshedTGT)
	}
}

// 跳转指向**白名单外**的 host 时必须拒绝（防止变成任意 URL 代理）。
func TestJiaowuSource_RejectsOffWhitelistRedirect(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: encryptForTest(t, "ticket-req-2", `{"st":"ST:FAKE"}`)},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "https://evil.example.com/steal",
		},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	_, err := src.FetchAcademic(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=x"})
	if err == nil {
		t.Fatal("跳向白名单外必须拒绝")
	}
	if !strings.Contains(err.Error(), "白名单") {
		t.Fatalf("错误信息应说明是白名单问题，实际 %v", err)
	}
}

var _ = http.MethodGet

// 换票请求必须带上客户端交来的全部 cookie（不只是 go-admin-tgt）。
func TestJiaowuSource_ExchangeSendsAllCookies(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: encryptForTest(t, "req-allck", `{"st":"ST:FAKE"}`)},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/index1.asp",
			headers:  map[string]string{"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/"},
		},
		"/jiaoshi/bangong/main/index1.asp":  {body: `<html>首页</html>`},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})

	cred := schoolauth.Credential{
		RawCookie: "go-admin-tgt=201690:TGT:abc; laravel_session=ls-value; XSRF-TOKEN=xsrf-value",
	}
	if _, err := src.FetchAcademic(context.Background(), cred); err != nil {
		t.Fatalf("FetchAcademic: %v", err)
	}

	if len(d.requests) == 0 {
		t.Fatal("应有请求")
	}
	exchangeCookie := d.requests[0].cookie
	for _, want := range []string{"go-admin-tgt=", "laravel_session=", "XSRF-TOKEN="} {
		if !strings.Contains(exchangeCookie, want) {
			t.Fatalf("换票请求必须带上 %s，实际 Cookie=%q", want, exchangeCookie)
		}
	}
}

// 结构化 cookie 列表同样要全带上。
func TestJiaowuSource_ExchangeSendsStructuredCookies(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {body: encryptForTest(t, "req-struct", `{"st":"ST:FAKE"}`)},
		"/jiaoshi/aspsso/caslogin.asp": {
			status:   302,
			location: "/jiaoshi/bangong/main/index1.asp",
			headers:  map[string]string{"Set-Cookie": "ASPSESSIONIDabc=xyz; Path=/"},
		},
		"/jiaoshi/bangong/main/index1.asp":  {body: `<html>首页</html>`},
		"/xuesheng/dangan/banji/bjiben.asp": {body: academicPageHTML},
	}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{
		Doer:          d,
		AuthBaseURL:   "https://auth.sicau.edu.cn",
		JiaowuBaseURL: "https://jiaowu.sicau.edu.cn",
	})
	cred := schoolauth.Credential{
		Cookies: []schoolauth.SessionCookie{
			{Name: "go-admin-tgt", Value: "T"},
			{Name: "laravel_session", Value: "L"},
		},
	}
	if _, err := src.FetchAcademic(context.Background(), cred); err != nil {
		t.Fatalf("FetchAcademic: %v", err)
	}
	exchangeCookie := d.requests[0].cookie
	if !strings.Contains(exchangeCookie, "laravel_session=L") {
		t.Fatalf("结构化 cookie 也应带上，实际 %q", exchangeCookie)
	}
}

// 没有 go-admin-tgt 但有其它 cookie 时，仍然要报「缺 tgt」——
// 因为换票的入口凭据是 tgt，其它 cookie 只是配套。
func TestJiaowuSource_StillRequiresTGT(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	src, _ := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	_, err := src.FetchAcademic(context.Background(), schoolauth.Credential{
		RawCookie: "laravel_session=x; XSRF-TOKEN=y",
	})
	if err == nil {
		t.Fatal("没有 tgt 时应报错")
	}
	if len(d.requests) != 0 {
		t.Fatalf("缺 tgt 时不应发请求，实际 %d 次", len(d.requests))
	}
}

// 按 tgt → 换票 → 建会话 → 取指定页面 的顺序取回页面内容。
func TestJiaowuSource_FetchPageFollowsTicketAndSession(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {
			body: encryptForTest(t, "req-fp",
				`{"st":"ST:FP","tgt":"T:FP","user":{"number":"202502204","name":"姚一飞"}}`),
		},
		"/jiaoshi/aspsso/caslogin.asp": {
			status: 302, location: "https://jiaowu.sicau.edu.cn/xuesheng/index.asp",
			headers: map[string]string{"Set-Cookie": "ASPSESSIONIDTEST=abc; path=/"},
		},
		"/xuesheng/index.asp": {
			status: 200, body: "<html>HOME</html>",
		},
		"/xuesheng/dangan/grxx.asp": {
			status: 200, body: "<html>个人档案</html>",
		},
	}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}

	body, err := src.FetchPage(context.Background(),
		schoolauth.Credential{RawCookie: "go-admin-tgt=T:OLD"}, "/xuesheng/dangan/grxx.asp")
	if err != nil {
		t.Fatalf("FetchPage 失败：%v", err)
	}
	if !strings.Contains(string(body), "个人档案") {
		t.Fatalf("应返回目标页面内容，实际 %q", string(body))
	}
	// 目标页请求必须带上建会话时拿到的 ASP cookie
	var sawTarget, carriedCookie bool
	for _, r := range d.requests {
		if strings.Contains(r.rawURL, "/xuesheng/dangan/grxx.asp") {
			sawTarget = true
			if strings.Contains(r.cookie, "ASPSESSIONIDTEST") {
				carriedCookie = true
			}
		}
	}
	if !sawTarget {
		t.Fatal("应请求目标页面")
	}
	if !carriedCookie {
		t.Fatal("目标页请求必须带上 ASP 会话 cookie")
	}
}

// 没有 tgt 时必须失败且不出站。
func TestJiaowuSource_FetchPageRequiresTgt(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	_, err = src.FetchPage(context.Background(), schoolauth.Credential{}, "/x")
	if err == nil {
		t.Fatal("无 tgt 时必须失败")
	}
	if n := len(d.requests); n != 0 {
		t.Fatalf("无凭据时不得出站，实际 %d 次", n)
	}
}

// 页面路径必须来自白名单域，不接受绝对 URL（防 SSRF）。
func TestJiaowuSource_FetchPageRejectsAbsoluteURL(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	src, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	for _, bad := range []string{"https://evil.example.com/x", "//evil.example.com/x"} {
		if _, err := src.FetchPage(context.Background(),
			schoolauth.Credential{RawCookie: "go-admin-tgt=T"}, bad); err == nil {
			t.Fatalf("绝对/协议相对 URL 必须被拒绝：%s", bad)
		}
	}
	if n := len(d.requests); n != 0 {
		t.Fatalf("非法路径不得出站，实际 %d 次", n)
	}
}
