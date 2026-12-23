package metaverse

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// MemoryRepo 是进程内内存存储实现（未配置 DATABASE_URL 与单元测试使用）。
type MemoryRepo struct {
	mu           sync.RWMutex
	nextID       int64
	mapsByKey    map[string]Map
	mapsByID     map[int64]Map
	mapVersions  map[int64]map[int]MapVersion
	roomsByKey   map[string]Room
	avatarsByID  map[int64]Avatar
	avatarsByKey map[avatarKey]int64
	now          func() time.Time
}

type avatarKey struct {
	userID int64
	sha    string
}

// NewMemoryRepo 创建带默认 campus 地图与 plaza-1 房间的内存仓库。
func NewMemoryRepo(now func() time.Time) *MemoryRepo {
	if now == nil {
		now = time.Now
	}
	ts := now()
	m := Map{
		ID:             1,
		MapKey:         "campus",
		DisplayName:    "农屿主广场",
		CurrentVersion: 1,
		Spawn:          Vec3{0, 0, 0},
		Bounds:         DefaultBounds(),
		UpdatedAt:      ts,
	}
	manifest := MapManifest{
		MapKey:  m.MapKey,
		Version: 1,
		Spawn:   m.Spawn,
		Bounds:  m.Bounds,
		Chunks:  []ChunkMeta{},
	}
	mb, _ := json.Marshal(manifest)
	mv := MapVersion{
		ID:           1,
		MapID:        m.ID,
		Version:      1,
		ManifestJSON: string(mb),
		PublishedAt:  ts,
	}
	r := Room{
		ID:         1,
		RoomKey:    "plaza-1",
		RoomType:   RoomTypePublic,
		MapID:      m.ID,
		MapKey:     m.MapKey,
		Title:      "主广场 1 线",
		Visibility: VisibilityPublic,
		MaxPlayers: DefaultMaxPlayers,
		Status:     RoomStatusActive,
		CreatedAt:  ts,
		UpdatedAt:  ts,
	}
	return &MemoryRepo{
		nextID:       10,
		mapsByKey:    map[string]Map{m.MapKey: m},
		mapsByID:     map[int64]Map{m.ID: m},
		mapVersions:  map[int64]map[int]MapVersion{m.ID: {1: mv}},
		roomsByKey:   map[string]Room{r.RoomKey: r},
		avatarsByID:  map[int64]Avatar{},
		avatarsByKey: map[avatarKey]int64{},
		now:          now,
	}
}

func (m *MemoryRepo) allocID() int64 {
	m.nextID++
	return m.nextID
}

func (m *MemoryRepo) GetMapByKey(_ context.Context, mapKey string) (Map, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.mapsByKey[mapKey]
	if !ok {
		return Map{}, ErrNotFound
	}
	return v, nil
}

func (m *MemoryRepo) GetMapByID(_ context.Context, mapID int64) (Map, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.mapsByID[mapID]
	if !ok {
		return Map{}, ErrNotFound
	}
	return v, nil
}

func (m *MemoryRepo) GetMapVersion(_ context.Context, mapID int64, version int) (MapVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	vs, ok := m.mapVersions[mapID]
	if !ok {
		return MapVersion{}, ErrNotFound
	}
	mv, ok := vs[version]
	if !ok {
		return MapVersion{}, ErrNotFound
	}
	return mv, nil
}

func (m *MemoryRepo) PublishMapVersion(_ context.Context, mapID int64, manifestJSON string, publishedBy *int64, spawn Vec3, bounds Bounds) (MapVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mp, ok := m.mapsByID[mapID]
	if !ok {
		return MapVersion{}, ErrNotFound
	}
	now := m.now()
	nextVer := mp.CurrentVersion + 1
	mp.CurrentVersion = nextVer
	mp.Spawn = spawn
	mp.Bounds = bounds
	mp.UpdatedAt = now
	m.mapsByID[mapID] = mp
	m.mapsByKey[mp.MapKey] = mp

	mv := MapVersion{
		ID:           m.allocID(),
		MapID:        mapID,
		Version:      nextVer,
		ManifestJSON: manifestJSON,
		PublishedBy:  publishedBy,
		PublishedAt:  now,
	}
	if m.mapVersions[mapID] == nil {
		m.mapVersions[mapID] = map[int]MapVersion{}
	}
	m.mapVersions[mapID][nextVer] = mv
	return mv, nil
}

func (m *MemoryRepo) ListRooms(_ context.Context, roomType RoomType) ([]Room, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Room, 0, len(m.roomsByKey))
	for _, r := range m.roomsByKey {
		if r.Status != RoomStatusActive {
			continue
		}
		if roomType != "" && r.RoomType != roomType {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RoomKey < out[j].RoomKey })
	return out, nil
}

func (m *MemoryRepo) GetRoomByKey(_ context.Context, roomKey string) (Room, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.roomsByKey[roomKey]
	if !ok || r.Status != RoomStatusActive {
		return Room{}, ErrNotFound
	}
	return r, nil
}

func (m *MemoryRepo) GetPersonalRoomByOwner(_ context.Context, ownerUserID int64) (Room, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.roomsByKey {
		if r.Status == RoomStatusActive && r.RoomType == RoomTypePersonal && r.OwnerUserID != nil && *r.OwnerUserID == ownerUserID {
			return r, nil
		}
	}
	return Room{}, ErrNotFound
}

func (m *MemoryRepo) CreateRoom(_ context.Context, r Room) (Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.roomsByKey[r.RoomKey]; ok && existing.Status == RoomStatusActive {
		return existing, nil
	}
	now := m.now()
	r.ID = m.allocID()
	if r.Status == "" {
		r.Status = RoomStatusActive
	}
	if r.MaxPlayers <= 0 {
		r.MaxPlayers = DefaultMaxPlayers
	}
	if r.MapKey == "" {
		if mp, ok := m.mapsByID[r.MapID]; ok {
			r.MapKey = mp.MapKey
		}
	}
	r.CreatedAt = now
	r.UpdatedAt = now
	m.roomsByKey[r.RoomKey] = r
	return r, nil
}

func (m *MemoryRepo) UpdateRoom(_ context.Context, roomKey string, title string, visibility Visibility, passwordHash *string) (Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.roomsByKey[roomKey]
	if !ok || r.Status != RoomStatusActive {
		return Room{}, ErrNotFound
	}
	if title != "" {
		r.Title = title
	}
	if visibility != "" {
		r.Visibility = visibility
	}
	if passwordHash != nil {
		r.PasswordHash = *passwordHash
	}
	r.UpdatedAt = m.now()
	m.roomsByKey[roomKey] = r
	return r, nil
}

func (m *MemoryRepo) UpsertAvatar(_ context.Context, a Avatar) (Avatar, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := avatarKey{userID: a.UserID, sha: a.SHA256}
	if id, ok := m.avatarsByKey[k]; ok {
		cur := m.avatarsByID[id]
		if a.IsCurrent && cur.Status == AvatarStatusActive {
			m.clearCurrentLocked(a.UserID)
			cur.IsCurrent = true
			m.avatarsByID[id] = cur
		}
		return cur, nil
	}
	if a.IsCurrent {
		m.clearCurrentLocked(a.UserID)
	}
	a.ID = m.allocID()
	if a.Status == "" {
		a.Status = AvatarStatusActive
	}
	a.CreatedAt = m.now()
	m.avatarsByID[a.ID] = a
	m.avatarsByKey[k] = a.ID
	return a, nil
}

func (m *MemoryRepo) clearCurrentLocked(userID int64) {
	for id, av := range m.avatarsByID {
		if av.UserID == userID && av.IsCurrent {
			av.IsCurrent = false
			m.avatarsByID[id] = av
		}
	}
}

func (m *MemoryRepo) ListAvatarsByUser(_ context.Context, userID int64) ([]Avatar, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Avatar
	for _, av := range m.avatarsByID {
		if av.UserID == userID {
			out = append(out, av)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryRepo) GetAvatarBySHA(_ context.Context, sha string) (Avatar, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, av := range m.avatarsByID {
		if av.SHA256 == sha && av.Status == AvatarStatusActive {
			return av, nil
		}
	}
	return Avatar{}, ErrNotFound
}

func (m *MemoryRepo) GetCurrentAvatar(_ context.Context, userID int64) (Avatar, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, av := range m.avatarsByID {
		if av.UserID == userID && av.IsCurrent && av.Status == AvatarStatusActive {
			return av, nil
		}
	}
	return Avatar{}, ErrNotFound
}

func (m *MemoryRepo) SetCurrentAvatar(_ context.Context, userID int64, sha string) (Avatar, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.avatarsByKey[avatarKey{userID: userID, sha: sha}]
	if !ok {
		return Avatar{}, ErrNotFound
	}
	av := m.avatarsByID[id]
	if av.Status != AvatarStatusActive {
		return Avatar{}, ErrNotFound
	}
	m.clearCurrentLocked(userID)
	av.IsCurrent = true
	m.avatarsByID[id] = av
	return av, nil
}

func (m *MemoryRepo) RejectAvatar(_ context.Context, avatarID int64) (Avatar, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	av, ok := m.avatarsByID[avatarID]
	if !ok {
		return Avatar{}, ErrNotFound
	}
	av.Status = AvatarStatusRejected
	av.IsCurrent = false
	m.avatarsByID[avatarID] = av
	return av, nil
}
