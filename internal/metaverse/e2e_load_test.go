package metaverse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/platform"
)

func setupTestServer(t *testing.T) (*httptest.Server, *Service) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()

	obj := platform.NewMemoryObjectStore()
	svc := New(Options{
		ObjectStore: obj,
		CanVisitFriend: func(_ context.Context, viewerID, ownerID int64) (bool, error) {
			return (viewerID == 2 && ownerID == 1) || (viewerID == 1 && ownerID == 2), nil
		},
		CheckText: func(_ context.Context, text string) (bool, string) {
			if strings.Contains(text, "badword") {
				return true, "badword"
			}
			return false, ""
		},
		RoomConfig: RoomConfig{
			MaxOnline:         100,
			TickInterval:      100 * time.Millisecond, // 10Hz 真实节奏
			GracePeriod:       5 * time.Second,
			EmptyIdlePublic:   30 * time.Second,
			EmptyIdlePersonal: 30 * time.Second,
		},
	})

	userIDOf := func(c *gin.Context) (int64, bool) {
		raw := c.GetHeader("X-Test-User")
		if raw == "" {
			return 0, false
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return 0, false
		}
		return id, true
	}

	Register(engine, svc, userIDOf)
	admin := engine.Group("/")
	RegisterAdmin(admin, svc, userIDOf)

	srv := httptest.NewServer(engine)
	t.Cleanup(func() {
		svc.Shutdown()
		srv.Close()
	})
	return srv, svc
}

func dialWS(t *testing.T, srvURL string, userID int64) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/metaverse/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("X-Test-User", strconv.FormatInt(userID, 10))
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("user %d dial ws failed: %v", userID, err)
	}
	return conn
}

func readFrameOfType(t *testing.T, conn *websocket.Conn, wantType string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timeout waiting for ws frame type=%q", wantType)
		}
		ctx, cancel := context.WithTimeout(context.Background(), remaining)
		_, raw, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read ws failed while waiting for %q: %v", wantType, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("invalid json frame: %s", string(raw))
		}
		if typ, _ := m["type"].(string); typ == wantType {
			return m
		}
	}
}

func sendJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write ws failed: %v", err)
	}
}

func uploadMultipart(t *testing.T, url string, userID int64, fields map[string]string, fileData []byte, filename string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(fileData)
	_ = mw.Close()

	req, err := http.NewRequest(http.MethodPost, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Test-User", strconv.FormatInt(userID, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestE2E_FullFlow(t *testing.T) {
	srv, _ := setupTestServer(t)

	// 1. 管理员上传地图分块并发布 v2。
	chunkData := makeMinimalGLB(t, 12)
	resp := uploadMultipart(t, srv.URL+"/admin/metaverse/maps/campus/chunks", 1, map[string]string{
		"chunkId":  "c_0_0",
		"priority": "0",
	}, chunkData, "c_0_0.glb")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload chunk failed: %d %s", resp.StatusCode, string(body))
	}
	var chunkMeta ChunkMeta
	if err := json.NewDecoder(resp.Body).Decode(&chunkMeta); err != nil {
		t.Fatal(err)
	}

	pubBody, _ := json.Marshal(PublishMapRequest{
		Scope:  "chunks",
		Chunks: []ChunkMeta{chunkMeta},
	})
	pubReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/metaverse/maps/campus/publish", bytes.NewReader(pubBody))
	pubReq.Header.Set("Content-Type", "application/json")
	pubReq.Header.Set("X-Test-User", "1")
	pubResp, err := http.DefaultClient.Do(pubReq)
	if err != nil || pubResp.StatusCode != http.StatusOK {
		t.Fatalf("publish map failed: err=%v status=%v", err, pubResp)
	}
	_ = pubResp.Body.Close()

	// 2. 用户拉取 manifest 并验证 ETag 304 缓存。
	mReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/metaverse/maps/campus/manifest", nil)
	mReq.Header.Set("X-Test-User", "1")
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("get manifest failed: err=%v", err)
	}
	etag := mResp.Header.Get("ETag")
	_ = mResp.Body.Close()
	if etag == "" {
		t.Fatal("expected ETag header on manifest")
	}
	mReq304, _ := http.NewRequest(http.MethodGet, srv.URL+"/metaverse/maps/campus/manifest", nil)
	mReq304.Header.Set("X-Test-User", "1")
	mReq304.Header.Set("If-None-Match", etag)
	mResp304, err := http.DefaultClient.Do(mReq304)
	if err != nil || mResp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d (err=%v)", mResp304.StatusCode, err)
	}
	_ = mResp304.Body.Close()

	// 3. 下载分块并逐字节校验。
	cReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/metaverse/maps/campus/chunks/c_0_0?hash="+chunkMeta.Hash, nil)
	cReq.Header.Set("X-Test-User", "1")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("download chunk failed: err=%v status=%d", err, cResp.StatusCode)
	}
	gotChunk, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if !bytes.Equal(gotChunk, chunkData) {
		t.Fatal("downloaded chunk mismatch")
	}

	// 4. Alice(1) 和 Bob(2) 连上 WS 进入 plaza-1。
	alice := dialWS(t, srv.URL, 1)
	defer alice.Close(websocket.StatusNormalClosure, "")
	bob := dialWS(t, srv.URL, 2)
	defer bob.Close(websocket.StatusNormalClosure, "")

	sendJSON(t, alice, map[string]any{"type": "join", "roomKey": "plaza-1"})
	snapA := readFrameOfType(t, alice, "room_snapshot", 2*time.Second)
	if int(snapA["mapVersion"].(float64)) != 2 {
		t.Fatalf("expected mapVersion=2, got %v", snapA["mapVersion"])
	}

	sendJSON(t, bob, map[string]any{"type": "join", "roomKey": "plaza-1"})
	_ = readFrameOfType(t, bob, "room_snapshot", 2*time.Second)
	joined := readFrameOfType(t, alice, "user_joined", 2*time.Second)
	if int(joined["entity"].(map[string]any)["userId"].(float64)) != 2 {
		t.Fatalf("unexpected user_joined: %v", joined)
	}

	// 5. Alice 移动，Bob 通过 10Hz state_batch 收到。
	sendJSON(t, alice, map[string]any{
		"type":  "move",
		"seq":   1,
		"state": "walking",
		"pos":   []float64{1.2, 0, 0.8},
		"rotY":  1.57,
	})
	batch := readFrameOfType(t, bob, "state_batch", 2*time.Second)
	if len(batch["entities"].([]any)) == 0 {
		t.Fatal("expected non-empty state_batch")
	}

	// 6. Alice 上传新皮肤，Bob 收到 avatar_changed 并可下载。
	avData := makeMinimalGLB(t, 24)
	avResp := uploadMultipart(t, srv.URL+"/metaverse/avatars", 1, map[string]string{"setCurrent": "true"}, avData, "alice.glb")
	if avResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload avatar failed: %d", avResp.StatusCode)
	}
	var av Avatar
	_ = json.NewDecoder(avResp.Body).Decode(&av)
	_ = avResp.Body.Close()

	avChanged := readFrameOfType(t, bob, "avatar_changed", 2*time.Second)
	if avChanged["avatarHash"].(string) != av.SHA256 {
		t.Fatalf("avatar hash mismatch: got %v want %s", avChanged["avatarHash"], av.SHA256)
	}
	dlReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/metaverse/avatars/"+av.SHA256+"/model", nil)
	dlReq.Header.Set("X-Test-User", "2")
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil || dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download avatar failed: err=%v status=%d", err, dlResp.StatusCode)
	}
	gotAv, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if !bytes.Equal(gotAv, avData) {
		t.Fatal("downloaded avatar bytes mismatch")
	}

	// 7. 聊天正常广播与敏感词拦截。
	sendJSON(t, alice, map[string]any{"type": "chat", "body": "你好农屿", "clientMsgId": "m-1"})
	chatMsg := readFrameOfType(t, bob, "chat", 2*time.Second)
	if chatMsg["body"].(string) != "你好农屿" {
		t.Fatalf("unexpected chat body: %v", chatMsg)
	}
	time.Sleep(1100 * time.Millisecond) // 跳过 1 msg/s 限频窗口
	sendJSON(t, alice, map[string]any{"type": "chat", "body": "this has badword", "clientMsgId": "m-2"})
	errFrame := readFrameOfType(t, alice, "error", 2*time.Second)
	if errFrame["code"].(string) != "forbidden" {
		t.Fatalf("expected forbidden for badword, got %v", errFrame)
	}

	// 8. 管理员再次发布 v3，双方收到 map_update。
	pubBody3, _ := json.Marshal(PublishMapRequest{Scope: "chunks", Chunks: []ChunkMeta{chunkMeta}})
	pubReq3, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/metaverse/maps/campus/publish", bytes.NewReader(pubBody3))
	pubReq3.Header.Set("Content-Type", "application/json")
	pubReq3.Header.Set("X-Test-User", "1")
	pubResp3, err := http.DefaultClient.Do(pubReq3)
	if err != nil || pubResp3.StatusCode != http.StatusOK {
		t.Fatalf("publish v3 failed: %v", err)
	}
	_ = pubResp3.Body.Close()
	mu := readFrameOfType(t, bob, "map_update", 2*time.Second)
	if int(mu["mapVersion"].(float64)) != 3 {
		t.Fatalf("expected mapVersion=3, got %v", mu["mapVersion"])
	}

	// 9. Alice 断线宽限期内重连，恢复状态。
	_ = alice.Close(websocket.StatusNormalClosure, "sim disconnect")
	time.Sleep(150 * time.Millisecond)
	alice2 := dialWS(t, srv.URL, 1)
	defer alice2.Close(websocket.StatusNormalClosure, "")
	sendJSON(t, alice2, map[string]any{"type": "join", "roomKey": "plaza-1"})
	snapA2 := readFrameOfType(t, alice2, "room_snapshot", 2*time.Second)
	if int(snapA2["mapVersion"].(float64)) != 3 {
		t.Fatalf("reconnected snapshot expected mapVersion=3, got %v", snapA2["mapVersion"])
	}
	t.Log("E2E full flow PASSED (map v2/v3, ETag 304, chunk download, WS join/move/batch, avatar upload/broadcast/download, chat/moderation, grace reconnect)")
}

func TestLoad_100ConcurrentUsers(t *testing.T) {
	srv, svc := setupTestServer(t)

	const (
		totalUsers = 100
		duration   = 3 * time.Second
	)

	var (
		joinLatenciesMu sync.Mutex
		joinLatencies   = make([]time.Duration, 0, totalUsers)

		sentMoves   atomic.Int64
		sentChats   atomic.Int64
		recvFrames  atomic.Int64
		recvBatches atomic.Int64
		errCount    atomic.Int64
	)

	ctx, cancel := context.WithTimeout(context.Background(), duration+10*time.Second)
	defer cancel()

	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(totalUsers)

	for i := 1; i <= totalUsers; i++ {
		uid := int64(i)
		go func() {
			defer wg.Done()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/metaverse/ws"
			hdr := http.Header{}
			hdr.Set("X-Test-User", strconv.FormatInt(uid, 10))

			t0 := time.Now()
			conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
			if err != nil {
				errCount.Add(1)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "done")

			joinMsg, _ := json.Marshal(map[string]any{"type": "join", "roomKey": "plaza-1"})
			if err := conn.Write(ctx, websocket.MessageText, joinMsg); err != nil {
				errCount.Add(1)
				return
			}

			// 等待首帧 room_snapshot。
			gotSnap := false
			for !gotSnap {
				_, raw, err := conn.Read(ctx)
				if err != nil {
					errCount.Add(1)
					return
				}
				var m map[string]any
				if json.Unmarshal(raw, &m) == nil && m["type"] == "room_snapshot" {
					gotSnap = true
				}
			}
			joinDur := time.Since(t0)
			joinLatenciesMu.Lock()
			joinLatencies = append(joinLatencies, joinDur)
			joinLatenciesMu.Unlock()

			// 启动读循环。
			readDone := make(chan struct{})
			readCtx, readCancel := context.WithCancel(ctx)
			go func() {
				defer close(readDone)
				for {
					_, raw, err := conn.Read(readCtx)
					if err != nil {
						return
					}
					recvFrames.Add(1)
					if bytes.Contains(raw, []byte(`"state_batch"`)) {
						recvBatches.Add(1)
					}
				}
			}()

			// 以 10Hz 发送移动包（小步合法速率），第 1 秒发一条聊天。
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.Now().Add(duration)
			var seq int64
			chatSent := false
			x := 0.0
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					readCancel()
					<-readDone
					return
				case <-ticker.C:
					seq++
					x += 0.3 // 3 units/sec << 12 units/sec limit
					if x > 20 {
						x = 0
					}
					msg, _ := json.Marshal(map[string]any{
						"type":  "move",
						"seq":   seq,
						"state": "walking",
						"pos":   []float64{x, 0, float64(uid%10) * 0.1},
						"rotY":  1.0,
					})
					if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
						errCount.Add(1)
						readCancel()
						<-readDone
						return
					}
					sentMoves.Add(1)
					if !chatSent && seq == 10 {
						chatSent = true
						cm, _ := json.Marshal(map[string]any{
							"type":        "chat",
							"body":        fmt.Sprintf("hi from %d", uid),
							"clientMsgId": fmt.Sprintf("c-%d", uid),
						})
						if err := conn.Write(ctx, websocket.MessageText, cm); err != nil {
							errCount.Add(1)
						} else {
							sentChats.Add(1)
						}
					}
				}
			}

			readCancel()
			_ = conn.Close(websocket.StatusNormalClosure, "bye")
			<-readDone
		}()
	}

	wg.Wait()
	elapsed := time.Since(start)
	activeRooms := svc.Rooms().ActiveRooms()

	sort.Slice(joinLatencies, func(i, j int) bool { return joinLatencies[i] < joinLatencies[j] })
	p := func(pct float64) time.Duration {
		if len(joinLatencies) == 0 {
			return 0
		}
		idx := int(float64(len(joinLatencies)-1) * pct)
		return joinLatencies[idx]
	}

	roomDist := make([]string, 0, len(activeRooms))
	for _, r := range activeRooms {
		roomDist = append(roomDist, fmt.Sprintf("%s=%d", r.RoomKey, r.OnlineCount))
	}
	sort.Strings(roomDist)

	t.Logf("=== 100人并发压测结果 ===")
	t.Logf("总耗时: %v | 活跃房间数: %d (%s)", elapsed.Round(time.Millisecond), len(activeRooms), strings.Join(roomDist, ", "))
	t.Logf("成功进房: %d/%d | 错误数: %d", len(joinLatencies), totalUsers, errCount.Load())
	t.Logf("进房延迟: p50=%v p95=%v max=%v", p(0.50).Round(time.Microsecond), p(0.95).Round(time.Microsecond), p(1.0).Round(time.Microsecond))
	t.Logf("发送: move=%d chat=%d | 接收: frames=%d state_batch=%d",
		sentMoves.Load(), sentChats.Load(), recvFrames.Load(), recvBatches.Load())
	t.Logf("吞吐: %.0f 下行帧/秒", float64(recvFrames.Load())/elapsed.Seconds())

	if len(joinLatencies) != totalUsers {
		t.Fatalf("期望 100 人全部成功进房，实际 %d", len(joinLatencies))
	}
	if errCount.Load() > 0 {
		t.Fatalf("压测期间出现 %d 个错误", errCount.Load())
	}
	if len(activeRooms) < 7 {
		t.Fatalf("100 人每房上限 15 人，期望至少 7 个房间，实际 %d", len(activeRooms))
	}
	if recvBatches.Load() == 0 {
		t.Fatal("未收到任何 state_batch 广播")
	}
}
