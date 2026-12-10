package schoolauth_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"golang.org/x/text/encoding/simplifiedchinese"
	"io"
	"net/http"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school/schoolauth"
	"strings"
	"testing"
	"time"
)

// mustHex 解码十六进制字符串，失败即终止用例。
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex 解码失败 %q：%v", s, err)
	}
	return b
}

// mustB64 解码标准 base64 字符串，失败即终止用例。
func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 解码失败：%v", err)
	}
	return b
}

// b64Of 把字节编码成标准 base64 字符串。
func b64Of(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// nopCloser 把 io.Reader 包装成 io.ReadCloser（测试用响应体）。
type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

// ioNopCloser 把字符串包成 io.ReadCloser。
func ioNopCloser(s string) io.ReadCloser { return nopCloser{strings.NewReader(s)} }

// cred 用 "名字=值" 形式的参数构造结构化的 Credential。
func cred(cookies ...string) schoolauth.Credential {
	c := schoolauth.Credential{}
	for _, kv := range cookies {
		parts := strings.SplitN(kv, "=", 2)
		c.Cookies = append(c.Cookies, schoolauth.SessionCookie{Name: parts[0], Value: parts[1]})
	}
	return c
}

// newMemTGTStore 构造一个空的内存 TicketStore。
func newMemTGTStore() *memTGTStore {
	return &memTGTStore{data: map[string]struct {
		sealed []byte
		exp    time.Time
	}{}}
}

// newTestManager 用内存 store 与固定时钟构造一个 TGTManager。
// 注意：memTGTStore 类型本身定义在 tgt_test.go，同包内可见。
func newTestManager(t *testing.T, store *memTGTStore, clock platform.Clock) *schoolauth.TGTManager {
	t.Helper()
	m, err := schoolauth.NewTGTManager(schoolauth.TGTManagerOptions{
		Store:  store,
		Cipher: platform.NewMockCipher("tgt-key-for-tests-32-bytes!!!!!"),
		Source: mustJiaowuSource(t),
		Clock:  clock,
	})
	if err != nil {
		t.Fatalf("NewTGTManager: %v", err)
	}
	return m
}

// encodeGBK 把字符串按 GBK 编码，用于构造真实的 GBK 页面样本。
func encodeGBK(s string) ([]byte, error) {
	enc := simplifiedchinese.GBK.NewEncoder()
	return enc.Bytes([]byte(s))
}

// academicPageHTML 是按实测表头构造的学籍页样本（UTF-8 版本）。
const academicPageHTML = `<html><head><meta charset="gb2312"></head><body>
<table class="tablebody">
<tr class="g_column">
<td>序</td><td>考生号</td><td>学号</td><td>姓名</td><td>性别</td>
<td>系别</td><td>专业</td><td>学制</td><td>培养层次</td><td>年级</td>
<td>班级</td><td>新专业</td><td>新班级</td><td>学籍状态</td><td>入学日期</td>
<td>民族</td><td>政治面貌</td><td>家庭通讯地址</td><td>火车站点</td>
<td>个人电话</td><td>家庭电话</td><td>特长</td><td>是否本人照片</td>
<td>锁定信息</td><td>核实和补充个人信息</td>
</tr>
<tr class="g_body_2">
<td>1</td><td>25650101151502</td><td>202502204</td><td>姚一飞</td><td>男</td>
<td>信息工程学院</td><td>数据科学与大数据技术（工学）</td><td>四年</td><td>本科</td><td>2025</td>
<td>大数据202503</td><td>数据科学与大数据技术</td><td>大数据202503</td><td>在读</td><td>2025-9-10</td>
<td>汉族</td><td>群众</td><td>新疆乌鲁木齐市</td><td>乌鲁木齐</td>
<td>17799611327</td><td>0991-1234567</td><td>无</td><td>否</td><td>无</td><td>无</td>
</tr>
</table>
</body></html>`

// encryptForTest 用与 ywtb 相同的算法加密信封内容，生成测试用的响应体。
//
// 参数 requestID 决定密钥；plaintext 是 data 字段解出来的明文。
func encryptForTest(t *testing.T, requestID, plaintext string) string {
	t.Helper()
	sum := md5.Sum([]byte(requestID + ":sicau-cas"))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}

	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	pt := make([]byte, len(plaintext)+pad)
	copy(pt, plaintext)
	for i := len(plaintext); i < len(pt); i++ {
		pt[i] = byte(pad)
	}

	iv := make([]byte, aes.BlockSize)
	for i := range iv {
		iv[i] = 0x11
	}
	out := make([]byte, len(pt))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, pt)

	raw := append(append([]byte{}, iv...), out...)
	env := map[string]any{
		"requestId": requestID,
		"code":      200,
		"msg":       "ok",
		"data":      base64.StdEncoding.EncodeToString(raw),
	}
	b, _ := json.Marshal(env)
	return string(b)
}

// scriptedDoer 按 URL 路径返回预设响应，并记录请求。
type scriptedDoer struct {
	// responses 键是路径（不含 host），值为响应。
	responses map[string]*scriptedResp
	// requests 记录收到的请求（顺序）。
	requests []*recordedReq
}

type scriptedResp struct {
	status   int
	body     string
	location string
	headers  map[string]string
}

type recordedReq struct {
	method  string
	host    string
	path    string
	rawURL  string
	cookie  string
	authHdr string
}

func (d *scriptedDoer) Do(_ context.Context, req *http.Request) (*http.Response, error) {
	d.requests = append(d.requests, &recordedReq{
		method:  req.Method,
		host:    req.URL.Hostname(),
		path:    req.URL.Path,
		rawURL:  req.URL.String(),
		cookie:  req.Header.Get("Cookie"),
		authHdr: req.Header.Get("authorization"),
	})

	if r, ok := d.responses[req.URL.String()]; ok {
		return buildResp(r), nil
	}
	if r, ok := d.responses[req.URL.Path]; ok {
		return buildResp(r), nil
	}
	return buildResp(&scriptedResp{status: 404, body: "not found"}), nil
}

func buildResp(r *scriptedResp) *http.Response {
	h := http.Header{}
	for k, v := range r.headers {
		h.Set(k, v)
	}
	if r.location != "" {
		h.Set("Location", r.location)
	}
	status := r.status
	if status == 0 {
		status = 200
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       ioNopCloser(r.body),
	}
}
