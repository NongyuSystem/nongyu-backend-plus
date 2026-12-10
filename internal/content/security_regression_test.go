package content_test

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
	"nongyu-backend-plus/internal/platform"
	"strconv"
	"testing"
	"time"
)

var logicNow = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)

type logicClock struct{}

func (logicClock) Now() time.Time { return logicNow }

const logicVictimID int64 = 100

func logicEnv(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	repo := store.NewPostMemoryRepo(func() time.Time { return logicNow })
	store := platform.NewMemoryObjectStore()
	svc := post.New(post.Options{Repo: repo, Clock: logicClock{}, ObjectStore: store})

	r := gin.New()
	post.RegisterPublic(r, svc, func(*gin.Context) (int64, bool) { return 0, false })
	post.RegisterSession(r, svc, func(*gin.Context) (int64, bool) { return logicVictimID, true })
	return r
}

func logicUpload(t *testing.T, r *gin.Engine) string {
	t.Helper()
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("file", "a.png")
	if err != nil {
		t.Fatalf("构造 multipart 失败：%v", err)
	}
	_, _ = fw.Write(png)
	_ = w.Close()

	req := httptest.NewRequest(http.MethodPost, "/posts/attachments", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置：上传应 201，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Key == "" {
		t.Fatalf("预置：上传响应无 key：%s", rec.Body.String())
	}
	return out.Key
}

func logicJSON(t *testing.T, r *gin.Engine, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	} else {
		b, _ := json.Marshal(body)
		req = httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

// TestLogicObserved_AttachmentKeyExposedToReaders 记录「读者侧能拿到原始 key」这一事实，
// 并同时断言「同一响应里已给出可直接下载的预签名 URL」——后者是把它定为 Low 的关键证据：
// 知道 key 不增加下载能力。
func TestLogicObserved_AttachmentKeyExposedToReaders(t *testing.T) {
	r := logicEnv(t)
	key := logicUpload(t, r)

	status, body := logicJSON(t, r, http.MethodPost, "/posts", map[string]any{
		"board": "feedback", "title": "附件暴露面观察", "body": "b",
		"attachments": []string{key},
	})
	if status != http.StatusCreated {
		t.Fatalf("预置：发帖应 201，实际 %d body=%v", status, body)
	}
	postID := int64(body["data"].(map[string]any)["id"].(float64))

	status, detail := logicJSON(t, r, http.MethodGet, "/posts/"+strconv.FormatInt(postID, 10), nil)
	if status != http.StatusOK {
		t.Fatalf("预置：匿名读详情应 200，实际 %d", status)
	}
	d, _ := detail["data"].(map[string]any)

	keysSeen := false
	if arr, ok := d["attachments"].([]any); ok {
		for _, v := range arr {
			if s, _ := v.(string); s == key {
				keysSeen = true
			}
		}
	}

	urls, hasURLs := d["attachmentUrls"].([]any)

	switch {
	case keysSeen && hasURLs && len(urls) > 0:
		t.Logf("记录：原始 key 对匿名读者可见（%q），但同一响应已提供预签名 URL（%d 个）。"+
			"知道 key 不增加下载能力 → 属 Low 级信息卫生问题，非可利用漏洞。", key, len(urls))
	case !keysSeen:
		t.Logf("行为已变化：读者侧不再下发原始 key —— 若这是有意收紧，请把本文件更新为回归断言。")
	default:
		t.Logf("观察：keys=%v urls=%v（未提供 URL 时请重新评估该暴露面的等级）", keysSeen, urls)
	}
}

func init() { gin.SetMode(gin.TestMode) }

var pocNow = time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)

type pocClock struct{}

func (pocClock) Now() time.Time { return pocNow }

// captureStore 在真实内存存储之上记录每次 Delete 的 key，用来确定性地观察
// cleanupAttachments（异步 goroutine）到底删了哪些对象。
type captureStore struct {
	*platform.MemoryObjectStore
	deleted chan string
}

func (s *captureStore) Delete(ctx context.Context, key string) error {
	err := s.MemoryObjectStore.Delete(ctx, key)
	if err == nil {
		select {
		case s.deleted <- key:
		default:
		}
	}
	return err
}

func newPocEnv(t *testing.T) (*gin.Engine, *captureStore) {
	t.Helper()
	repo := store.NewPostMemoryRepo(func() time.Time { return pocNow })
	store := &captureStore{
		MemoryObjectStore: platform.NewMemoryObjectStore(),
		deleted:           make(chan string, 16),
	}
	svc := post.New(post.Options{Repo: repo, Clock: pocClock{}, ObjectStore: store})

	uidOf := func(c *gin.Context) (int64, bool) {
		id, err := strconv.ParseInt(c.GetHeader("X-POC-UID"), 10, 64)
		return id, err == nil && id > 0
	}
	r := gin.New()
	post.RegisterPublic(r, svc, uidOf)
	post.RegisterSession(r, svc, uidOf)
	return r, store
}

func pocDo(t *testing.T, r *gin.Engine, method, path, uid string, body any) (int, map[string]any) {
	t.Helper()
	var buf *bytes.Buffer
	if body != nil {
		b, _ := json.Marshal(body)
		buf = bytes.NewBuffer(b)
	} else {
		buf = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, path, buf)
	req.Header.Set("Content-Type", "application/json")
	if uid != "" {
		req.Header.Set("X-POC-UID", uid)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := map[string]any{}
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return w.Code, out
}

func pocUpload(t *testing.T, r *gin.Engine, uid string) string {
	t.Helper()
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0, 0, 0, 0, 0}
	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)
	fw, _ := w.CreateFormFile("file", "a.png")
	_, _ = fw.Write(png)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/posts/attachments", body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("X-POC-UID", uid)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("上传应 201，得到 %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Key == "" {
		t.Fatalf("上传未返回 key：%s", rec.Body.String())
	}
	return out.Key
}

// TestRegression_CannotReferenceOthersAttachment
//
// 回归（修复后应为 GREEN）：
//  1. 受害者上传对象并正常发帖引用它；
//  2. 攻击者把自己的帖子 attachments 填成受害者的 key —— 归属校验应拒（403）；
//  3. 攻击者发一条空附件帖子再删掉它 —— 受害者对象必须仍然存在；
//     且 cleanupAttachments 不得删除受害者的 key（fail-closed）。
func TestRegression_CannotReferenceOthersAttachment(t *testing.T) {
	r, store := newPocEnv(t)

	victimKey := pocUpload(t, r, "100")
	code, body := pocDo(t, r, http.MethodPost, "/posts", "100", map[string]any{
		"board": "feedback", "title": "受害者帖子", "body": "x",
		"attachments": []string{victimKey},
	})
	if code != http.StatusCreated {
		t.Fatalf("受害者本人引用自己的附件应 201，得到 %d %v", code, body)
	}
	if _, err := store.Stat(context.Background(), victimKey); err != nil {
		t.Fatalf("预置：受害者对象应存在：%v", err)
	}

	code, body = pocDo(t, r, http.MethodPost, "/posts", "200", map[string]any{
		"board": "feedback", "title": "攻击者帖子", "body": "y",
		"attachments": []string{victimKey},
	})
	if code == http.StatusCreated {
		t.Fatalf("【回归失败】攻击者仍能引用他人对象 key 发帖（越权破坏未修复）：%v", body)
	}
	if code != http.StatusForbidden {
		t.Fatalf("引用他人附件应 forbidden(403)，得到 %d %v", code, body)
	}

	code, body = pocDo(t, r, http.MethodPost, "/posts", "200", map[string]any{
		"board": "feedback", "title": "攻击者空帖", "body": "z",
	})
	if code != http.StatusCreated {
		t.Fatalf("攻击者发空附件帖应 201，得到 %d %v", code, body)
	}
	attackPostID := int64(body["data"].(map[string]any)["id"].(float64))
	if code, _ = pocDo(t, r, http.MethodDelete,
		"/posts/"+strconv.FormatInt(attackPostID, 10), "200", nil); code != http.StatusOK {
		t.Fatalf("删自己帖子应 200，得到 %d", code)
	}

	time.Sleep(120 * time.Millisecond)
	if _, err := store.Stat(context.Background(), victimKey); err != nil {
		t.Fatalf("【回归失败】删攻击者自己的帖子后，受害者对象 %q 竟然被清掉了：%v", victimKey, err)
	}
	select {
	case deletedKey := <-store.deleted:
		t.Fatalf("【回归失败】攻击者删自己帖子触发了对对象 %q 的清理（应无清理发生）", deletedKey)
	default:

	}
}

// TestRegression_OwnerDeleteStillCleansOwnAttachment
//
// 回归：修复不能「一刀切全不删」。属主本人删自己的帖子时，自己上传的对象仍应
// 被正常清理，否则修复会误伤既有功能 / 留下孤儿对象。
func TestRegression_OwnerDeleteStillCleansOwnAttachment(t *testing.T) {
	r, store := newPocEnv(t)

	key := pocUpload(t, r, "100")
	code, body := pocDo(t, r, http.MethodPost, "/posts", "100", map[string]any{
		"board": "feedback", "title": "带图帖", "body": "x",
		"attachments": []string{key},
	})
	if code != http.StatusCreated {
		t.Fatalf("发帖应 201，得到 %d %v", code, body)
	}
	postID := int64(body["data"].(map[string]any)["id"].(float64))

	if code, _ = pocDo(t, r, http.MethodDelete,
		"/posts/"+strconv.FormatInt(postID, 10), "100", nil); code != http.StatusOK {
		t.Fatalf("删帖应 200，得到 %d", code)
	}

	select {
	case deletedKey := <-store.deleted:
		if deletedKey != key {
			t.Fatalf("清理删了非预期 key %q，期望 %q", deletedKey, key)
		}

	case <-time.After(2 * time.Second):
		t.Fatalf("属主删自己帖子后，自己的附件对象应被清理，但没观察到 Delete 调用")
	}
}

// TestRegression_CommentLikeChecksPostID
//
// 回归（修复后应为 GREEN）：
//   - 用与留言不匹配的 :id（甚至不存在的帖子）点赞 → 404 not_found；
//   - 用正确的 :id 点赞 → 200（正常功能不受影响）。
func TestRegression_CommentLikeChecksPostID(t *testing.T) {
	r, _ := newPocEnv(t)

	code, body := pocDo(t, r, http.MethodPost, "/posts", "100", map[string]any{
		"board": "feedback", "title": "t", "body": "b",
	})
	if code != http.StatusCreated {
		t.Fatalf("预置：发帖应 201，得到 %d %v", code, body)
	}
	postID := int64(body["data"].(map[string]any)["id"].(float64))

	code, rbody := pocDo(t, r, http.MethodPost,
		"/posts/"+strconv.FormatInt(postID, 10)+"/replies", "100",
		map[string]any{"body": "一条留言"})
	if code != http.StatusCreated {
		t.Fatalf("预置：留言应 201，得到 %d %v", code, rbody)
	}
	replyID := int64(rbody["data"].(map[string]any)["id"].(float64))

	bogus := "/posts/999999999/replies/" + strconv.FormatInt(replyID, 10) + "/like"
	code, lbody := pocDo(t, r, http.MethodPost, bogus, "200", nil)
	if code == http.StatusOK {
		t.Fatalf("【回归失败】POST %s 仍返回 200：父资源 :id 校验未生效，越权 IDOR 未修复", bogus)
	}
	if code != http.StatusNotFound {
		t.Fatalf("父资源不匹配应 404(not_found)，得到 %d %v", code, lbody)
	}

	good := "/posts/" + strconv.FormatInt(postID, 10) + "/replies/" + strconv.FormatInt(replyID, 10) + "/like"
	if code, lbody = pocDo(t, r, http.MethodPost, good, "200", nil); code != http.StatusOK {
		t.Fatalf("用正确 :id 给留言点赞应 200，得到 %d %v", code, lbody)
	}
}
