package schoolauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"nongyu-backend-plus/internal/school/schoolauth"
	"strings"
	"testing"
)

// 真实样本：requestId 与去掉 IV 前的完整 data。
// 注意：这是**已过期**的一次会话响应，不含有效凭据。
const (
	sampleRequestID = "d925d02ff19462ba0816dcc11221e679"
	sampleIVHex     = "e91f656a952ffd78311f63e154d0efc7"
	sampleCipherB64 = "TuRC4C2ae0gkk0FyHrMe0H0xnktLm3MEEb2PnKgnVaa1ZNsR4LCcH+uJwptynr0hSImp83kPkBz+66tFAH1IDIhHoL4zh5Yy7Tg8EnjJrkPKnq4AqaSml5CpVgd9DwMSTSisDyfp0AQWZPcuKY2MSoW/dhjN7eKDCF/ZOVV1fquwor8yoigpPKu+2okKdAtkyb1M2konMJdcLAyJegKLNeqAk2IRftKZlKkFhBOlYWsVk7PY46XPh305hNNlIJL1qxilRpVRu/nb7ZRH6MoE5KAnlrzNLThj2TiWlgj8V1vPkSDLIGnyzq22UxxS/0Eu+OlNLkeKejF4Tu1uuvG7bBT+SvWFBhTBDJ01BxMJhWfvPwz2yfbFA0Cpo5PfZ05rlmVWiSnCM6rBxIFu9/2FX218HB/Xs1AgD+gk7GeYg5n6TxHx2xtfKIxNZxFb0WaoELMSyU6/U1jm6ofrKHyg/bWW4TKsrOK+lXGaw4VBCRWbnCzMK8UgZbd9ApoAJj6E"
)

// TestDecryptYWTB_RealSample 用真实样本验证：能解出学号与完整身份证号。
func TestDecryptYWTB_RealSample(t *testing.T) {

	full := sampleIVHex + sampleCipherB64
	_ = full

	ivBytes := mustHex(t, sampleIVHex)
	ct := mustB64(t, sampleCipherB64)
	dataB64 := b64Of(append(ivBytes, ct...))

	plain, err := schoolauth.DecryptYWTB(sampleRequestID, dataB64)
	if err != nil {
		t.Fatalf("DecryptYWTB: %v", err)
	}

	var got struct {
		Number string `json:"number"`
		Name   string `json:"name"`
		IDCard string `json:"idcard"`
		Unit   string `json:"unit"`
	}
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatalf("明文不是合法 JSON：%v\n明文：%s", err, plain)
	}
	if got.Number != "202502204" {
		t.Fatalf("学号不符：%q", got.Number)
	}
	if got.Name != "姚一飞" {
		t.Fatalf("姓名不符：%q", got.Name)
	}

	if got.IDCard != "650102200701142614" {
		t.Fatalf("身份证号不符：%q", got.IDCard)
	}
	if got.Unit != "信息工程学院" {
		t.Fatalf("所属单位不符：%q", got.Unit)
	}
}

// 错误的 requestId 必须解密失败，而不是解出乱码当成功。
func TestDecryptYWTB_WrongRequestIDFails(t *testing.T) {
	ivBytes := mustHex(t, sampleIVHex)
	ct := mustB64(t, sampleCipherB64)
	dataB64 := b64Of(append(ivBytes, ct...))

	plain, err := schoolauth.DecryptYWTB("00000000000000000000000000000000", dataB64)
	if err == nil {

		if json.Valid(plain) {
			t.Fatalf("错误 requestId 竟解出合法 JSON：%s", plain)
		}
		return
	}
	if !strings.Contains(err.Error(), "填充") {
		t.Logf("错误类型：%v（可接受）", err)
	}
}

func TestDecryptYWTB_RejectsBadInput(t *testing.T) {
	cases := []struct{ name, reqID, data string }{
		{"缺 requestId", "", b64Of(make([]byte, 32))},
		{"data 非 base64", "abc", "!!!not-base64!!!"},
		{"密文过短", "abc", b64Of([]byte{1, 2, 3})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := schoolauth.DecryptYWTB(c.reqID, c.data); err == nil {
				t.Fatal("应报错")
			}
		})
	}
}

type envelopeDoer struct {
	body   string
	status int
	// 记录收到的请求头，用于断言 Bearer 与 cookie 都传了。
	gotAuth   string
	gotCookie string
	gotPath   string
	gotMethod string
}

func (d *envelopeDoer) Do(_ context.Context, req *http.Request) (*http.Response, error) {
	d.gotAuth = req.Header.Get("authorization")
	d.gotCookie = req.Header.Get("Cookie")
	d.gotPath = req.URL.Path
	d.gotMethod = req.Method
	st := d.status
	if st == 0 {
		st = 200
	}
	return &http.Response{StatusCode: st, Body: ioNopCloser(d.body)}, nil
}

// 只有 tgt（真实链路形态）时，能从换票响应取到学号与姓名。
func TestYWTBSource_TgtOnlyReadsIdentityFromCasTicket(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {
			body: encryptForTest(t, "req-tgtonly",
				`{"callbackUrl":"https://jiaowu.sicau.edu.cn/x?ticket=ST%3A1","st":"ST:1",`+
					`"tgt":"201690:TGT:NEW","user":{"id":201690,"number":"202502204","name":"姚一飞",`+
					`"phone":"17799611327","group":[{"id":1,"alias":"本科生"}]},"uuid":""}`),
		},
	}}
	jw, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	src, err := schoolauth.NewYWTBSource(schoolauth.YWTBOptions{Doer: d, Exchanger: jw})
	if err != nil {
		t.Fatalf("NewYWTBSource: %v", err)
	}

	cred := schoolauth.Credential{RawCookie: "go-admin-tgt=201690:TGT:OLD"}
	raw, err := src.FetchIdentity(context.Background(), cred)
	if err != nil {
		t.Fatalf("只有 tgt 时必须能取到身份，实际失败：%v", err)
	}
	if raw.StudentNo != "202502204" {
		t.Fatalf("学号应来自换票响应 user.number，实际 %q", raw.StudentNo)
	}
	if raw.Name != "姚一飞" {
		t.Fatalf("姓名应来自换票响应 user.name，实际 %q", raw.Name)
	}

	if raw.College != "" || raw.IDCardFull != "" {
		t.Fatalf("换票路径不应有学院/身份证，实际 college=%q id=%q", raw.College, raw.IDCardFull)
	}
	// 应当真的走了换票端点
	var hit bool
	for _, r := range d.requests {
		if strings.Contains(r.rawURL, "/api/v1/cas/login") {
			hit = true
		}
	}
	if !hit {
		t.Fatal("应通过换票端点取身份")
	}
}

// 没有任何 tgt 时，必须给出可识别错误，且不得发出任何请求。
func TestYWTBSource_NoTgtFailsWithoutOutbound(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{}}
	jw, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	src, err := schoolauth.NewYWTBSource(schoolauth.YWTBOptions{Doer: d, Exchanger: jw})
	if err != nil {
		t.Fatalf("NewYWTBSource: %v", err)
	}
	_, err = src.FetchIdentity(context.Background(), schoolauth.Credential{})
	if err == nil {
		t.Fatal("无 tgt 时必须失败")
	}
	if !strings.Contains(err.Error(), "go-admin-tgt") {
		t.Fatalf("错误应点明缺哪个凭据，实际 %q", err.Error())
	}
	if n := len(d.requests); n != 0 {
		t.Fatalf("无凭据时不得发出任何出站请求，实际 %d 次", n)
	}
}

// 换票响应没有学号时，必须失败而不是返回空身份。
func TestYWTBSource_TicketWithoutStudentNoFails(t *testing.T) {
	d := &scriptedDoer{responses: map[string]*scriptedResp{
		"/api/v1/cas/login": {
			body: encryptForTest(t, "req-nonumber",
				`{"st":"ST:1","tgt":"T","user":{"id":1,"name":"无学号"}}`),
		},
	}}
	jw, err := schoolauth.NewJiaowuSource(schoolauth.JiaowuOptions{Doer: d})
	if err != nil {
		t.Fatalf("NewJiaowuSource: %v", err)
	}
	src, err := schoolauth.NewYWTBSource(schoolauth.YWTBOptions{Doer: d, Exchanger: jw})
	if err != nil {
		t.Fatalf("NewYWTBSource: %v", err)
	}
	_, err = src.FetchIdentity(context.Background(), schoolauth.Credential{RawCookie: "go-admin-tgt=X"})
	if err == nil {
		t.Fatal("换票响应无学号时必须失败")
	}
}
