package xsgz

// 学工 PC 端三个子应用的低层客户端：请假（leave）、校外住宿/走读（extern）、文件查询（fileQuery）。
//
// 它们都是挂在同一个域名下的 qiankun 微前端：
//
//	/gateway/zovecenter-saip-xg-app-leave/
//	/gateway/zovecenter-saip-sg-app-day-boarder/
//	/gateway/zovecenter-saip-xg-app-file-look-manage/
//
// 请求头（2026-12-22 从学生端静态资源确认，且真实调用验证）：
//   - H-Zove-Source：leave/fileQuery 是 20000，走读是 30000
//   - H-Zove-TenantId：XG
//   - H-Zove-AppKey：对应子应用 appKey
//   - H-Zove-UserLevel：XS
//   - H-Zove-Token：先用 TGTManager 的 tgt 换出的 token；PC 子应用要求先 EnterHall
//
// 注意：走读的应用 appKey 是 zovecenter-saip-sg-app-day-boarder（sg 而不是 xg）；
// 文件查询前端默认 AppKey 字符串末尾带了一个零宽空格，实际使用的 appKey 是干净值
// zovecenter-saip-xg-app-file-look-manage（服务列表里给出的也是这个）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"

	"nongyu-backend-plus/internal/platform"
)

type portalApp struct {
	key    string
	source string
}

var (
	leaveApp = portalApp{key: "zovecenter-saip-xg-app-leave", source: "20000"}
	// 走读子应用（校外住宿/走读）的 appKey 属于 sg 租户：sg-app-day-boarder。
	dayBoarderApp = portalApp{key: "zovecenter-saip-sg-app-day-boarder", source: "30000"}
	fileQueryApp  = portalApp{key: "zovecenter-saip-xg-app-file-look-manage", source: "20000"}
)

const (
	portalTenant       = "XG"
	portalUserLevel    = "XS"
	portalUploadPath   = "biz-common/protected-file-upload"
	portalMaxBodyBytes = 2 << 20
)

// PortalClient 通过 qiankun 子应用网关访问某 appKey 下的接口。
// 每次调用传入 token 与 JSON 体，返回上游信封里的 data（原样 RawMessage）。
func portalRequest(ctx context.Context, doer platform.HTTPDoer, baseURL, token string,
	app portalApp, method, path string, body []byte) (json.RawMessage, error) {
	if doer == nil {
		return nil, fmt.Errorf("xsgz: 请求需要 HTTPDoer")
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("xsgz: 缺少 access token")
	}
	if baseURL == "" {
		baseURL = "https://" + host
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	u := strings.TrimRight(baseURL, "/") + "/gateway/" + app.key + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", pcUserAgent)
	req.Header.Set("H-Zove-Token", strings.TrimSpace(token))
	req.Header.Set("H-Zove-Source", app.source)
	req.Header.Set("H-Zove-TenantId", portalTenant)
	req.Header.Set("H-Zove-AppKey", app.key)
	req.Header.Set("H-Zove-UserLevel", portalUserLevel)

	resp, err := doer.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("xsgz: %s 请求失败：%w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, portalMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	return parsePortalEnvelope(resp.StatusCode, raw)
}

const pcUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

func parsePortalEnvelope(status int, raw []byte) (json.RawMessage, error) {
	var env struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	perr := json.Unmarshal(raw, &env)
	if status == http.StatusUnauthorized || (perr == nil && env.Code == "401") {
		return nil, fmt.Errorf("%w：HTTP %d %s", ErrUpstreamAuth, status, strings.TrimSpace(env.Message))
	}
	if perr != nil {
		if status != http.StatusOK {
			return nil, &UpstreamError{Status: status, Code: fmt.Sprintf("HTTP_%d", status), Message: "上游返回非 JSON 响应"}
		}
		return nil, fmt.Errorf("xsgz: 响应解析失败：%w", perr)
	}
	if status != http.StatusOK || env.Code != "0" {
		return nil, &UpstreamError{Status: status, Code: env.Code, Message: env.Message}
	}
	return env.Data, nil
}

// ── 文件查询 ────────────────────────────────────────────────────────

const fileQueryPath = "look-file"

// FileQueryList 转发「文件查询」列表（look-file/page-list）。
func FileQueryList(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, fileQueryApp, http.MethodPost, fileQueryPath+"/page-list", nonNilJSON(body))
}

// FileQueryDetail 转发「文件查询」详情（look-file）；body 至少要有 uuid，可带 key。
func FileQueryDetail(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, fileQueryApp, http.MethodPost, fileQueryPath, nonNilJSON(body))
}

// FileQueryResources 取某个文件资源组（PDF 逐页图片）的列表。
func FileQueryResources(ctx context.Context, doer platform.HTTPDoer, baseURL, token, groupUUID string) (json.RawMessage, error) {
	if !validSignUUID(groupUUID) {
		return nil, fmt.Errorf("xsgz: 资源组 uuid 不合法")
	}
	p := "biz-common/list-group-resource?groupUuid=" + url.QueryEscape(groupUUID)
	return portalRequest(ctx, doer, baseURL, token, fileQueryApp, http.MethodPost, p, []byte(`{}`))
}

// FileQueryPreview 取某个文件资源（PDF 页面图片 / 附件）的预览 data URL。
// 上游 /oss/public/preview 需要浏览器 cookie，这里改用子应用的 protected-file-preview
// （参数 filePath 传资源 uuid，返回 data:image/...;base64,... 字符串）。
func FileQueryPreview(ctx context.Context, doer platform.HTTPDoer, baseURL, token, filePath string) (json.RawMessage, error) {
	if !validSignUUID(filePath) {
		return nil, fmt.Errorf("xsgz: 资源 uuid 不合法")
	}
	p := "biz-common/protected-file-preview?filePath=" + url.QueryEscape(filePath)
	return portalRequest(ctx, doer, baseURL, token, fileQueryApp, http.MethodGet, p, nil)
}

// ── 请假 ────────────────────────────────────────────────────────────

// LeaveConfig 取请假配置（开放申请、销假方式、须知等）。
func LeaveConfig(ctx context.Context, doer platform.HTTPDoer, baseURL, token string) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodGet, "leaveConfig/queryLeaveConfig", nil)
}

// LeaveList 转发请假记录查询（leaveInfo/page）。
func LeaveList(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPost, "leaveInfo/page", nonNilJSON(body))
}

// LeaveDetail 转发假条详情（leaveActivity/detail）；body 至少要有 uuid。
func LeaveDetail(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPost, "leaveActivity/detail", nonNilJSON(body))
}

// LeaveApply 转交/续假申请（leaveActivity/apply/{handleType}）；handleType 通常是 XS01。
func LeaveApply(ctx context.Context, doer platform.HTTPDoer, baseURL, token, handleType string, body []byte) (json.RawMessage, error) {
	if !validHandleType(handleType) {
		return nil, fmt.Errorf("xsgz: handleType 不合法")
	}
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPut,
		"leaveActivity/apply/"+url.PathEscape(handleType), nonNilJSON(body))
}

// LeaveModify 转发请假修改（leaveInfo/modify）。
func LeaveModify(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPut, "leaveInfo/modify", nonNilJSON(body))
}

// LeaveCancel 转发撤销请假（leaveInfo/cancelLeave）。
func LeaveCancel(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPut, "leaveInfo/cancelLeave", nonNilJSON(body))
}

// LeaveReportBack 转发销假（leaveInfo/reportBack）。
func LeaveReportBack(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, leaveApp, http.MethodPut, "leaveInfo/reportBack", nonNilJSON(body))
}

// LeaveUploadAttachment 转发请假附件上传（biz-common/protected-file-upload）。
func LeaveUploadAttachment(ctx context.Context, doer platform.HTTPDoer, baseURL, token, groupID, fileName string, content []byte) (json.RawMessage, error) {
	return portalUpload(ctx, doer, baseURL, token, leaveApp, groupID, fileName, content)
}

// ── 校外住宿（走读）─────────────────────────────────────────────────

// DayBoarderBatch 取当前走读申请批次（student-apply/batch-list）。
func DayBoarderBatch(ctx context.Context, doer platform.HTTPDoer, baseURL, token string) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodPost, "student-apply/batch-list", []byte(`{}`))
}

// DayBoarderMyApplications 取我的走读申请列表（student-apply/my-apply-list）。
func DayBoarderMyApplications(ctx context.Context, doer platform.HTTPDoer, baseURL, token string) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodPost, "student-apply/my-apply-list", []byte(`{}`))
}

// DayBoarderDetail 取某条走读申请详情（student-apply/{uuid}）。
func DayBoarderDetail(ctx context.Context, doer platform.HTTPDoer, baseURL, token, uuid string) (json.RawMessage, error) {
	if !validSignUUID(uuid) {
		return nil, ErrInvalidUUID
	}
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodGet, "student-apply/"+url.PathEscape(uuid), nil)
}

// DayBoarderApply 转发新建走读申请（student-apply/apply）。
func DayBoarderApply(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodPost, "student-apply/apply", nonNilJSON(body))
}

// DayBoarderUpdate 转发修改走读申请（PUT student-apply）。
func DayBoarderUpdate(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodPut, "student-apply", nonNilJSON(body))
}

// DayBoarderNext 转发走读申请流程「下一步」（student-apply/next）。
func DayBoarderNext(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, body []byte) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodPost, "student-apply/next", nonNilJSON(body))
}

// DayBoarderSafetyLetterGet 取走读安全责任承诺书（student-apply-safety-letter）。
func DayBoarderSafetyLetterGet(ctx context.Context, doer platform.HTTPDoer, baseURL, token string) (json.RawMessage, error) {
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, http.MethodGet, "student-apply-safety-letter", nil)
}

// DayBoarderSafetyLetterSave 保存走读安全责任承诺书（POST 新建 / PUT 修改）。
func DayBoarderSafetyLetterSave(ctx context.Context, doer platform.HTTPDoer, baseURL, token, method string, body []byte) (json.RawMessage, error) {
	if method != http.MethodPost && method != http.MethodPut {
		return nil, fmt.Errorf("xsgz: 不支持的保存方法")
	}
	return portalRequest(ctx, doer, baseURL, token, dayBoarderApp, method, "student-apply-safety-letter", nonNilJSON(body))
}

// DayBoarderUploadAttachment 转发走读附件上传（biz-common/protected-file-upload）。
func DayBoarderUploadAttachment(ctx context.Context, doer platform.HTTPDoer, baseURL, token, groupID, fileName string, content []byte) (json.RawMessage, error) {
	return portalUpload(ctx, doer, baseURL, token, dayBoarderApp, groupID, fileName, content)
}

// ── 公共：上传 ──────────────────────────────────────────────────────

func portalUpload(ctx context.Context, doer platform.HTTPDoer, baseURL, token string, app portalApp,
	groupID, fileName string, content []byte) (json.RawMessage, error) {
	if doer == nil {
		return nil, fmt.Errorf("xsgz: 上传需要 HTTPDoer")
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("xsgz: 上传缺少 token")
	}
	if baseURL == "" {
		baseURL = "https://" + host
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "file"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("groupId", groupID); err != nil {
		return nil, fmt.Errorf("xsgz: 构造上传表单失败：%w", err)
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename="%s"`, escapeQuotes(fileName)))
	h.Set("Content-Type", "application/octet-stream")
	part, err := mw.CreatePart(h)
	if err != nil {
		return nil, fmt.Errorf("xsgz: 构造上传文件字段失败：%w", err)
	}
	if _, err := part.Write(content); err != nil {
		return nil, fmt.Errorf("xsgz: 写上传文件失败：%w", err)
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("xsgz: 关闭上传表单失败：%w", err)
	}

	u := strings.TrimRight(baseURL, "/") + "/gateway/" + app.key + "/" + portalUploadPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("User-Agent", pcUserAgent)
	req.Header.Set("H-Zove-Token", strings.TrimSpace(token))
	req.Header.Set("H-Zove-Source", app.source)
	req.Header.Set("H-Zove-TenantId", portalTenant)
	req.Header.Set("H-Zove-AppKey", app.key)
	req.Header.Set("H-Zove-UserLevel", portalUserLevel)

	resp, err := doer.Do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("xsgz: 上传请求失败：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, portalMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	return parsePortalEnvelope(resp.StatusCode, raw)
}

func nonNilJSON(body []byte) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return []byte(`{}`)
	}
	return body
}

func validHandleType(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
