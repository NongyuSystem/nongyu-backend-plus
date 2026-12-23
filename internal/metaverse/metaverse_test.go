package metaverse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// fakeClock 便于精确推进时间测试宽限期与空房回收。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeSink struct {
	mu     sync.Mutex
	frames [][]byte
	closed bool
}

func (s *fakeSink) Send(payload []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	s.frames = append(s.frames, cp)
	return true
}

func (s *fakeSink) Close(_ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func (s *fakeSink) lastType() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 {
		return ""
	}
	var m struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(s.frames[len(s.frames)-1], &m)
	return m.Type
}

// makeMinimalGLB 构造一个最小合法 glTF 2.0 二进制 (.glb) 用于测试。
func makeMinimalGLB(t *testing.T, triangleVerts int) []byte {
	t.Helper()
	doc := map[string]any{
		"asset":     map[string]any{"version": "2.0"},
		"accessors": []map[string]any{{"count": triangleVerts}},
		"meshes": []map[string]any{
			{
				"primitives": []map[string]any{
					{"attributes": map[string]int{"POSITION": 0}},
				},
			},
		},
	}
	jb, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	// JSON chunk 需 4 字节对齐（空格填充）。
	for len(jb)%4 != 0 {
		jb = append(jb, ' ')
	}
	total := 12 + 8 + len(jb)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, glbMagic)
	_ = binary.Write(&buf, binary.LittleEndian, glbVersion2)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(total))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(jb)))
	_ = binary.Write(&buf, binary.LittleEndian, glbChunkJSON)
	buf.Write(jb)
	return buf.Bytes()
}

func TestValidateGLB(t *testing.T) {
	valid := makeMinimalGLB(t, 36)
	info, err := ValidateGLB(valid, DefaultMaxAvatarBytes)
	if err != nil {
		t.Fatalf("合法 GLB 校验失败: %v", err)
	}
	if info.TriangleCount != 12 {
		t.Fatalf("期望三角形数 12，实际 %d", info.TriangleCount)
	}
	if !isValidSHA256(info.SHA256) {
		t.Fatalf("sha256 格式非法: %q", info.SHA256)
	}

	if _, err := ValidateGLB([]byte("not a glb file!!"), DefaultMaxAvatarBytes); err == nil {
		t.Fatal("非法魔数应报错")
	}
	if _, err := ValidateGLB(valid, 10); err == nil {
		t.Fatal("超限大小应报错")
	}
}

func TestStateMachineAndMoveChecks(t *testing.T) {
	if !CanTransition(StateIdle, StateWalking) {
		t.Fatal("idle -> walking 应合法")
	}
	if CanTransition(StateSitting, StateRunning) {
		t.Fatal("sitting -> running 应被拒绝")
	}
	if !validateMoveSpeed(Vec3{0, 0, 0}, Vec3{1, 0, 0}, time.Now(), time.Now().Add(200*time.Millisecond), DefaultMaxSpeedPerSec) {
		t.Fatal("正常移速应放行")
	}
	if validateMoveSpeed(Vec3{0, 0, 0}, Vec3{50, 0, 0}, time.Now(), time.Now().Add(100*time.Millisecond), DefaultMaxSpeedPerSec) {
		t.Fatal("瞬移超速应被拒绝")
	}
}

func TestPublicOverflowAndLazyReap(t *testing.T) {
	clk := newFakeClock()
	svc := New(Options{
		Clock: clk,
		RoomConfig: RoomConfig{
			MaxOnline:         30,
			TickInterval:      20 * time.Millisecond,
			GracePeriod:       5 * time.Second,
			EmptyIdlePublic:   10 * time.Second,
			EmptyIdlePersonal: 10 * time.Second,
			Now:               clk.Now,
		},
	})
	defer svc.Shutdown()

	ctx := context.Background()
	// 16 人加入 plaza-1：第 16 人应自动溢出到 plaza-2。
	for uid := int64(1); uid <= 16; uid++ {
		sink := &fakeSink{}
		snap, joined, rec, err := svc.JoinRoom(ctx, uid, "plaza-1", "", sink)
		if err != nil {
			t.Fatalf("用户 %d 进房失败: %v", uid, err)
		}
		if len(snap) == 0 {
			t.Fatalf("用户 %d 应收到快照", uid)
		}
		broadcastTo(rec, joined)
	}
	c1, ok1 := svc.Rooms().OnlineCount("plaza-1")
	c2, ok2 := svc.Rooms().OnlineCount("plaza-2")
	if !ok1 || c1 != 15 {
		t.Fatalf("期望 plaza-1 为 15 人，实际 %d (ok=%v)", c1, ok1)
	}
	if !ok2 || c2 != 1 {
		t.Fatalf("期望 plaza-2 为 1 人，实际 %d (ok=%v)", c2, ok2)
	}

	// 用户 16 离开后，推进时钟触发空房回收。
	svc.Rooms().LeaveUser(16, "leave")
	clk.Advance(15 * time.Second)
	a2 := svc.Rooms().GetActor("plaza-2")
	if a2 != nil {
		a2.onTick(clk.Now())
	}
	if svc.Rooms().GetActor("plaza-2") != nil {
		t.Fatal("plaza-2 空置超时后应被回收")
	}
}

func TestPersonalRoomAccessAndKick(t *testing.T) {
	clk := newFakeClock()
	svc := New(Options{
		Clock: clk,
		CanVisitFriend: func(_ context.Context, viewerID, ownerID int64) (bool, error) {
			return viewerID == 2 && ownerID == 1, nil
		},
		RoomConfig: RoomConfig{
			TickInterval: 50 * time.Millisecond,
			KickBanTTL:   5 * time.Minute,
			Now:          clk.Now,
		},
	})
	defer svc.Shutdown()
	ctx := context.Background()

	room, err := svc.EnsurePersonalRoom(ctx, 1)
	if err != nil {
		t.Fatalf("创建个人房失败: %v", err)
	}
	if _, err := svc.UpdatePersonalRoom(ctx, 1, room.RoomKey, "我的小屋", VisibilityFriends, nil); err != nil {
		t.Fatalf("更新个人房失败: %v", err)
	}

	// 非好友 3 被拒；好友 2 可进。
	if _, _, _, err := svc.JoinRoom(ctx, 3, room.RoomKey, "", &fakeSink{}); err == nil {
		t.Fatal("非好友应被拒绝进入仅好友房")
	}
	s1, s2 := &fakeSink{}, &fakeSink{}
	if _, _, _, err := svc.JoinRoom(ctx, 1, room.RoomKey, "", s1); err != nil {
		t.Fatalf("房主进房失败: %v", err)
	}
	if _, _, _, err := svc.JoinRoom(ctx, 2, room.RoomKey, "", s2); err != nil {
		t.Fatalf("好友进房失败: %v", err)
	}

	// 房主踢出用户 2，5 分钟内不能再进。
	actor := svc.Rooms().GetActor(room.RoomKey)
	if _, _, _, err := actor.kick(1, 2, clk.Now()); err != nil {
		t.Fatalf("房主踢人失败: %v", err)
	}
	if _, _, _, err := svc.JoinRoom(ctx, 2, room.RoomKey, "", &fakeSink{}); err == nil {
		t.Fatal("被踢用户在封禁期内应禁止再次进房")
	}
	if code, ok := apperr.CodeOf(err); ok && code != apperr.CodeForbidden {
		t.Fatalf("意外错误码: %s", code)
	}
}

func TestMapPublishAndAvatarBroadcast(t *testing.T) {
	clk := newFakeClock()
	obj := platform.NewMemoryObjectStore()
	svc := New(Options{
		ObjectStore: obj,
		Clock:       clk,
		CheckText: func(_ context.Context, text string) (bool, string) {
			if text == "badword" {
				return true, "badword"
			}
			return false, ""
		},
		RoomConfig: RoomConfig{
			TickInterval: 50 * time.Millisecond,
			Now:          clk.Now,
		},
	})
	defer svc.Shutdown()
	ctx := context.Background()

	s1 := &fakeSink{}
	if _, _, _, err := svc.JoinRoom(ctx, 1, "plaza-1", "", s1); err != nil {
		t.Fatalf("进房失败: %v", err)
	}

	// 上传并发布地图分块，验证在线房间收到 map_update。
	chunkData := makeMinimalGLB(t, 9)
	meta, err := svc.UploadMapChunk(ctx, "campus", "c_0_0", chunkData, 0)
	if err != nil {
		t.Fatalf("上传分块失败: %v", err)
	}
	mv, err := svc.PublishMapVersion(ctx, "campus", nil, PublishMapRequest{
		Scope:  "chunks",
		Chunks: []ChunkMeta{meta},
	})
	if err != nil {
		t.Fatalf("发布地图失败: %v", err)
	}
	if mv.Version != 2 {
		t.Fatalf("期望新版本为 2，实际 %d", mv.Version)
	}
	if got := s1.lastType(); got != "map_update" {
		t.Fatalf("期望收到 map_update，实际 %q", got)
	}

	// 上传皮肤模型并切换，验证在线房间收到 avatar_changed。
	avData := makeMinimalGLB(t, 18)
	av, err := svc.UploadAvatar(ctx, 1, avData, true)
	if err != nil {
		t.Fatalf("上传皮肤失败: %v", err)
	}
	if got := s1.lastType(); got != "avatar_changed" {
		t.Fatalf("期望收到 avatar_changed，实际 %q", got)
	}
	rc, _, err := svc.OpenAvatarModel(ctx, av.SHA256)
	if err != nil {
		t.Fatalf("下载皮肤失败: %v", err)
	}
	_ = rc.Close()

	// 聊天敏感词拦截。
	if _, _, err := svc.SendChat(ctx, 1, "badword", "c1"); err == nil {
		t.Fatal("敏感词应被拦截")
	}
	frame, rec, err := svc.SendChat(ctx, 1, "你好农屿", "c2")
	if err != nil || len(frame) == 0 || len(rec) != 1 {
		t.Fatalf("正常聊天失败: err=%v len=%d rec=%d", err, len(frame), len(rec))
	}
}
