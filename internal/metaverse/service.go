package metaverse

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// Options 组装 Metaverse Service 的依赖。
type Options struct {
	Repo           Repo
	ObjectStore    platform.ObjectStore
	Clock          platform.Clock
	CanVisitFriend CanVisitFriendFunc
	CheckText      CheckTextFunc
	MaxAvatarBytes int64
	MaxChunkBytes  int64
	RoomConfig     RoomConfig
}

// Service 提供农屿元宇宙的HTTP与WebSocket业务能力。
type Service struct {
	repo           Repo
	store          platform.ObjectStore
	clock          platform.Clock
	canVisitFriend CanVisitFriendFunc
	checkText      CheckTextFunc
	maxAvatarBytes int64
	maxChunkBytes  int64
	rooms          *RoomManager
}

// New 创建 Service。
func New(opts Options) *Service {
	clock := opts.Clock
	if clock == nil {
		clock = &platform.RealClock{}
	}
	repo := opts.Repo
	if repo == nil {
		repo = NewMemoryRepo(clock.Now)
	}
	rc := opts.RoomConfig
	if rc.Now == nil {
		rc.Now = clock.Now
	}
	maxAvatar := opts.MaxAvatarBytes
	if maxAvatar <= 0 {
		maxAvatar = DefaultMaxAvatarBytes
	}
	maxChunk := opts.MaxChunkBytes
	if maxChunk <= 0 {
		maxChunk = DefaultMaxChunkBytes
	}
	return &Service{
		repo:           repo,
		store:          opts.ObjectStore,
		clock:          clock,
		canVisitFriend: opts.CanVisitFriend,
		checkText:      opts.CheckText,
		maxAvatarBytes: maxAvatar,
		maxChunkBytes:  maxChunk,
		rooms:          NewRoomManager(rc),
	}
}

// Rooms 返回底层的房间管理器句柄（用于测试与优雅停机）。
func (s *Service) Rooms() *RoomManager {
	return s.rooms
}

// Shutdown 关闭全部活跃房间 Actor。
func (s *Service) Shutdown() {
	s.rooms.Shutdown()
}

// GetMapManifest 获取指定地图当前生效版本的清单（原文透传）。
func (s *Service) GetMapManifest(ctx context.Context, mapKey string) (Map, MapVersion, error) {
	m, err := s.repo.GetMapByKey(ctx, mapKey)
	if err != nil {
		return Map{}, MapVersion{}, mapRepoErr(err, "地图不存在")
	}
	mv, err := s.repo.GetMapVersion(ctx, m.ID, m.CurrentVersion)
	if err != nil {
		return Map{}, MapVersion{}, mapRepoErr(err, "地图版本清单不存在")
	}
	return m, mv, nil
}

// OpenMapChunk 流式读取地图分块 .glb 文件。
func (s *Service) OpenMapChunk(ctx context.Context, mapKey, chunkID, wantHash string) (io.ReadCloser, ChunkMeta, error) {
	if s.store == nil {
		return nil, ChunkMeta{}, apperr.Errorf(apperr.CodeNotFound, "对象存储未配置")
	}
	if !isSafeIdentifier(chunkID) {
		return nil, ChunkMeta{}, apperr.Errorf(apperr.CodeValidationFailed, "分块 ID 非法")
	}
	_, mv, err := s.GetMapManifest(ctx, mapKey)
	if err != nil {
		return nil, ChunkMeta{}, err
	}
	var manifest MapManifest
	if err := json.Unmarshal([]byte(mv.ManifestJSON), &manifest); err != nil {
		return nil, ChunkMeta{}, err
	}
	var found *ChunkMeta
	for i := range manifest.Chunks {
		if manifest.Chunks[i].ChunkID == chunkID {
			found = &manifest.Chunks[i]
			break
		}
	}
	if found == nil {
		return nil, ChunkMeta{}, apperr.Errorf(apperr.CodeNotFound, "分块不存在")
	}
	if wantHash != "" && found.Hash != wantHash {
		return nil, ChunkMeta{}, apperr.Errorf(apperr.CodeConflict, "分块哈希不匹配，请刷新清单")
	}
	key := found.ObjectKey
	if key == "" {
		key = formatChunkObjectKey(mapKey, mv.Version, chunkID)
	}
	rc, err := s.store.Get(ctx, key)
	if errors.Is(err, platform.ErrObjectNotFound) {
		return nil, ChunkMeta{}, apperr.Errorf(apperr.CodeNotFound, "分块文件不存在")
	}
	if err != nil {
		return nil, ChunkMeta{}, err
	}
	return rc, *found, nil
}

// UploadMapChunk 管理员上传单个地图分块 .glb。
func (s *Service) UploadMapChunk(ctx context.Context, mapKey, chunkID string, data []byte, priority int) (ChunkMeta, error) {
	if s.store == nil {
		return ChunkMeta{}, apperr.Errorf(apperr.CodeNotFound, "对象存储未配置")
	}
	if !isSafeIdentifier(chunkID) {
		return ChunkMeta{}, apperr.Errorf(apperr.CodeValidationFailed, "分块 ID 仅允许字母数字下划线和连字符")
	}
	m, err := s.repo.GetMapByKey(ctx, mapKey)
	if err != nil {
		return ChunkMeta{}, mapRepoErr(err, "地图不存在")
	}
	info, err := ValidateGLB(data, s.maxChunkBytes)
	if err != nil {
		return ChunkMeta{}, err
	}
	nextVer := m.CurrentVersion + 1
	key := formatChunkObjectKey(mapKey, nextVer, chunkID)
	if _, err := s.store.Put(ctx, key, bytes.NewReader(data), info.SizeBytes, "model/gltf-binary"); err != nil {
		return ChunkMeta{}, err
	}
	return ChunkMeta{
		ChunkID:       chunkID,
		Hash:          info.SHA256,
		Size:          info.SizeBytes,
		Priority:      priority,
		TriangleCount: info.TriangleCount,
		ObjectKey:     key,
	}, nil
}

// PublishMapRequest 管理端发布地图新版本请求。
type PublishMapRequest struct {
	Scope   string      `json:"scope"` // "all" 或 "chunks"
	Spawn   *Vec3       `json:"spawn,omitempty"`
	Bounds  *Bounds     `json:"bounds,omitempty"`
	Chunks  []ChunkMeta `json:"chunks"`
	Removed []string    `json:"removed,omitempty"`
}

// PublishMapVersion 发布新地图版本并向所有在线房间推送 map_update。
func (s *Service) PublishMapVersion(ctx context.Context, mapKey string, adminID *int64, req PublishMapRequest) (MapVersion, error) {
	m, err := s.repo.GetMapByKey(ctx, mapKey)
	if err != nil {
		return MapVersion{}, mapRepoErr(err, "地图不存在")
	}
	scope := req.Scope
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "chunks" {
		return MapVersion{}, apperr.Errorf(apperr.CodeValidationFailed, "scope 仅支持 all 或 chunks")
	}
	spawn := m.Spawn
	if req.Spawn != nil {
		spawn = *req.Spawn
	}
	bounds := m.Bounds
	if req.Bounds != nil {
		bounds = *req.Bounds
	}

	var mergedChunks []ChunkMeta
	changed := make([]string, 0, len(req.Chunks))
	for _, c := range req.Chunks {
		changed = append(changed, c.ChunkID)
	}

	if scope == "chunks" {
		if prev, err := s.repo.GetMapVersion(ctx, m.ID, m.CurrentVersion); err == nil {
			var prevManifest MapManifest
			if json.Unmarshal([]byte(prev.ManifestJSON), &prevManifest) == nil {
				removedSet := make(map[string]bool, len(req.Removed))
				for _, rid := range req.Removed {
					removedSet[rid] = true
				}
				updateMap := make(map[string]ChunkMeta, len(req.Chunks))
				for _, c := range req.Chunks {
					updateMap[c.ChunkID] = c
				}
				seen := make(map[string]bool)
				for _, old := range prevManifest.Chunks {
					if removedSet[old.ChunkID] {
						continue
					}
					if upd, ok := updateMap[old.ChunkID]; ok {
						mergedChunks = append(mergedChunks, upd)
					} else {
						mergedChunks = append(mergedChunks, old)
					}
					seen[old.ChunkID] = true
				}
				for _, c := range req.Chunks {
					if !seen[c.ChunkID] {
						mergedChunks = append(mergedChunks, c)
					}
				}
			}
		} else {
			mergedChunks = req.Chunks
		}
	} else {
		mergedChunks = req.Chunks
	}

	manifest := MapManifest{
		MapKey:  m.MapKey,
		Version: m.CurrentVersion + 1,
		Spawn:   spawn,
		Bounds:  bounds,
		Chunks:  mergedChunks,
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		return MapVersion{}, err
	}
	mv, err := s.repo.PublishMapVersion(ctx, m.ID, string(mb), adminID, spawn, bounds)
	if err != nil {
		return MapVersion{}, err
	}
	s.rooms.BroadcastMapUpdate(mapKey, mv.Version, scope, changed, req.Removed, spawn, bounds)
	return mv, nil
}

// UploadAvatar 校验并保存用户皮肤 .glb 模型。
func (s *Service) UploadAvatar(ctx context.Context, userID int64, data []byte, setCurrent bool) (Avatar, error) {
	if s.store == nil {
		return Avatar{}, apperr.Errorf(apperr.CodeNotFound, "对象存储未配置")
	}
	info, err := ValidateGLB(data, s.maxAvatarBytes)
	if err != nil {
		return Avatar{}, err
	}
	key := formatAvatarObjectKey(userID, info.SHA256)
	if _, err := s.store.Put(ctx, key, bytes.NewReader(data), info.SizeBytes, "model/gltf-binary"); err != nil {
		return Avatar{}, err
	}
	av, err := s.repo.UpsertAvatar(ctx, Avatar{
		UserID:        userID,
		SHA256:        info.SHA256,
		ObjectKey:     key,
		SizeBytes:     info.SizeBytes,
		TriangleCount: info.TriangleCount,
		Status:        AvatarStatusActive,
		IsCurrent:     setCurrent,
	})
	if err != nil {
		return Avatar{}, err
	}
	if av.IsCurrent {
		s.rooms.BroadcastAvatarChanged(userID, av.SHA256)
	}
	return av, nil
}

// SwitchAvatar 切换当前使用的皮肤并广播通知。
func (s *Service) SwitchAvatar(ctx context.Context, userID int64, sha string) (Avatar, error) {
	if !isValidSHA256(sha) {
		return Avatar{}, apperr.Errorf(apperr.CodeValidationFailed, "sha256 格式非法")
	}
	av, err := s.repo.SetCurrentAvatar(ctx, userID, sha)
	if err != nil {
		return Avatar{}, mapRepoErr(err, "皮肤模型不存在或不可用")
	}
	s.rooms.BroadcastAvatarChanged(userID, av.SHA256)
	return av, nil
}

// ListMyAvatars 返回用户的全部皮肤记录。
func (s *Service) ListMyAvatars(ctx context.Context, userID int64) ([]Avatar, error) {
	return s.repo.ListAvatarsByUser(ctx, userID)
}

// OpenAvatarModel 按内容哈希流式读取皮肤 .glb 文件。
func (s *Service) OpenAvatarModel(ctx context.Context, sha string) (io.ReadCloser, Avatar, error) {
	if s.store == nil {
		return nil, Avatar{}, apperr.Errorf(apperr.CodeNotFound, "对象存储未配置")
	}
	if !isValidSHA256(sha) {
		return nil, Avatar{}, apperr.Errorf(apperr.CodeValidationFailed, "sha256 格式非法")
	}
	av, err := s.repo.GetAvatarBySHA(ctx, sha)
	if err != nil {
		return nil, Avatar{}, mapRepoErr(err, "皮肤模型不存在")
	}
	rc, err := s.store.Get(ctx, av.ObjectKey)
	if errors.Is(err, platform.ErrObjectNotFound) {
		return nil, Avatar{}, apperr.Errorf(apperr.CodeNotFound, "皮肤文件不存在")
	}
	if err != nil {
		return nil, Avatar{}, err
	}
	return rc, av, nil
}

// RejectAvatar 管理端下架违规皮肤并通知用户所在房间回落默认模型。
func (s *Service) RejectAvatar(ctx context.Context, avatarID int64) (Avatar, error) {
	av, err := s.repo.RejectAvatar(ctx, avatarID)
	if err != nil {
		return Avatar{}, mapRepoErr(err, "皮肤模型不存在")
	}
	s.rooms.BroadcastAvatarChanged(av.UserID, "")
	return av, nil
}

// ListRooms 返回房间列表，并合并运行态弹性分线与实时在线人数。
func (s *Service) ListRooms(ctx context.Context, roomType RoomType) ([]RoomView, error) {
	persisted, err := s.repo.ListRooms(ctx, roomType)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(persisted))
	out := make([]RoomView, 0, len(persisted))
	for _, r := range persisted {
		seen[r.RoomKey] = true
		count, active := s.rooms.OnlineCount(r.RoomKey)
		out = append(out, RoomView{
			RoomKey:     r.RoomKey,
			RoomType:    r.RoomType,
			MapKey:      r.MapKey,
			OwnerUserID: r.OwnerUserID,
			Title:       r.Title,
			Visibility:  r.Visibility,
			HasPassword: r.PasswordHash != "",
			OnlineCount: count,
			MaxPlayers:  r.MaxPlayers,
			Active:      active,
		})
	}
	for _, act := range s.rooms.ActiveRooms() {
		if seen[act.RoomKey] {
			continue
		}
		if roomType != "" && act.RoomType != roomType {
			continue
		}
		out = append(out, act)
	}
	return out, nil
}

// EnsurePersonalRoom 获取或创建本人的个人房间。
func (s *Service) EnsurePersonalRoom(ctx context.Context, ownerID int64) (Room, error) {
	if r, err := s.repo.GetPersonalRoomByOwner(ctx, ownerID); err == nil {
		return r, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Room{}, err
	}
	m, err := s.repo.GetMapByKey(ctx, "campus")
	if err != nil {
		return Room{}, mapRepoErr(err, "默认地图不存在")
	}
	owner := ownerID
	return s.repo.CreateRoom(ctx, Room{
		RoomKey:     fmt.Sprintf("personal-%d", ownerID),
		RoomType:    RoomTypePersonal,
		MapID:       m.ID,
		MapKey:      m.MapKey,
		OwnerUserID: &owner,
		Title:       fmt.Sprintf("用户 %d 的空间", ownerID),
		Visibility:  VisibilityPublic,
		MaxPlayers:  DefaultMaxPlayers,
		Status:      RoomStatusActive,
	})
}

// UpdatePersonalRoom 房主修改房间标题、可见性或密码。
func (s *Service) UpdatePersonalRoom(ctx context.Context, ownerID int64, roomKey, title string, visibility Visibility, password *string) (Room, error) {
	r, err := s.repo.GetRoomByKey(ctx, roomKey)
	if err != nil {
		return Room{}, mapRepoErr(err, "房间不存在")
	}
	if r.OwnerUserID == nil || *r.OwnerUserID != ownerID {
		return Room{}, apperr.Errorf(apperr.CodeForbidden, "仅房主可以修改房间设置")
	}
	if visibility != "" && visibility != VisibilityPublic && visibility != VisibilityFriends && visibility != VisibilityPassword && visibility != VisibilityPrivate {
		return Room{}, apperr.Errorf(apperr.CodeValidationFailed, "visibility 非法")
	}
	var pwHash *string
	if password != nil {
		if *password == "" {
			empty := ""
			pwHash = &empty
		} else {
			h, err := hashPassword(*password)
			if err != nil {
				return Room{}, err
			}
			pwHash = &h
		}
	}
	return s.repo.UpdateRoom(ctx, roomKey, strings.TrimSpace(title), visibility, pwHash)
}

// JoinRoom 处理客户端通过 WS 进房（含权限校验、公共房弹性分线）。
func (s *Service) JoinRoom(ctx context.Context, userID int64, roomKey, password string, sink ClientSink) ([]byte, []byte, []ClientSink, error) {
	r, err := s.repo.GetRoomByKey(ctx, roomKey)
	if err != nil {
		return nil, nil, nil, mapRepoErr(err, "房间不存在")
	}
	if err := s.checkRoomAccess(ctx, r, userID, password); err != nil {
		return nil, nil, nil, err
	}
	m, err := s.repo.GetMapByID(ctx, r.MapID)
	if err != nil {
		return nil, nil, nil, mapRepoErr(err, "房间绑定地图不存在")
	}
	avatarHash := ""
	if av, err := s.repo.GetCurrentAvatar(ctx, userID); err == nil {
		avatarHash = av.SHA256
	}
	_, snap, joined, rec, err := s.rooms.JoinWithOverflow(r, m, userID, avatarHash, sink)
	return snap, joined, rec, err
}

func (s *Service) checkRoomAccess(ctx context.Context, r Room, userID int64, password string) error {
	if r.OwnerUserID != nil && *r.OwnerUserID == userID {
		return nil
	}
	switch r.Visibility {
	case VisibilityPublic, "":
		return nil
	case VisibilityPrivate:
		return apperr.Errorf(apperr.CodeForbidden, "该房间仅房主可进入")
	case VisibilityFriends:
		if r.OwnerUserID == nil || s.canVisitFriend == nil {
			return apperr.Errorf(apperr.CodeForbidden, "仅好友可进入该房间")
		}
		ok, err := s.canVisitFriend(ctx, userID, *r.OwnerUserID)
		if err != nil || !ok {
			return apperr.Errorf(apperr.CodeForbidden, "仅好友可进入该房间")
		}
		return nil
	case VisibilityPassword:
		if !verifyPassword(r.PasswordHash, password) {
			return apperr.Errorf(apperr.CodeForbidden, "房间密码错误")
		}
		return nil
	default:
		return apperr.Errorf(apperr.CodeForbidden, "房间不可访问")
	}
}

// SendChat 校验长度与敏感词后向当前房间广播聊天消息。
func (s *Service) SendChat(ctx context.Context, userID int64, body, clientMsgID string) ([]byte, []ClientSink, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, nil, apperr.Errorf(apperr.CodeValidationFailed, "消息不能为空")
	}
	if utf8.RuneCountInString(body) > DefaultMaxChatLen {
		return nil, nil, apperr.Errorf(apperr.CodeValidationFailed, "消息长度不能超过 %d 字符", DefaultMaxChatLen)
	}
	if s.checkText != nil {
		if blocked, _ := s.checkText(ctx, body); blocked {
			return nil, nil, apperr.Errorf(apperr.CodeForbidden, "消息包含敏感词")
		}
	}
	a := s.rooms.RoomOfUser(userID)
	if a == nil {
		return nil, nil, apperr.Errorf(apperr.CodeNotFound, "当前不在房间内")
	}
	frame, rec := a.addChat(userID, body, clientMsgID, s.clock.Now())
	return frame, rec, nil
}

func mapRepoErr(err error, notFoundMsg string) error {
	if errors.Is(err, ErrNotFound) {
		return apperr.Errorf(apperr.CodeNotFound, "%s", notFoundMsg)
	}
	return err
}

func isSafeIdentifier(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	h := sha256.Sum256(append(salt, []byte(pw)...))
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(h[:]), nil
}

func verifyPassword(stored, pw string) bool {
	parts := strings.SplitN(stored, ":", 2)
	if len(parts) != 2 {
		return false
	}
	salt, err := hex.DecodeString(parts[0])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	got := sha256.Sum256(append(salt, []byte(pw)...))
	return subtle.ConstantTimeCompare(got[:], want) == 1
}

// Helper: ensure code doesn't leak unused imports.
var _ = time.Second
