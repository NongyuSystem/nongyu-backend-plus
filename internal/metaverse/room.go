package metaverse

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"nongyu-backend-plus/internal/apperr"
)

// ClientSink 表示一个向客户端投递字节帧的抽象（WS 连接实现此接口，测试可用假件）。
type ClientSink interface {
	Send(payload []byte) bool
	Close(reason string)
}

type peerEntry struct {
	userID     int64
	sink       ClientSink
	entity     EntitySnapshot
	lastMoveAt time.Time
	graceUntil time.Time
	offline    bool
}

// RoomConfig 是 RoomManager 与 RoomActor 的可调参数。
type RoomConfig struct {
	MaxOnline         int
	TickInterval      time.Duration
	GracePeriod       time.Duration
	EmptyIdlePersonal time.Duration
	EmptyIdlePublic   time.Duration
	KickBanTTL        time.Duration
	RecentChatsLimit  int
	MaxSpeedPerSec    float64
	Now               func() time.Time
}

func (c *RoomConfig) withDefaults() RoomConfig {
	out := *c
	if out.MaxOnline <= 0 {
		out.MaxOnline = DefaultMaxOnline
	}
	if out.TickInterval <= 0 {
		out.TickInterval = DefaultTickInterval
	}
	if out.GracePeriod <= 0 {
		out.GracePeriod = DefaultGracePeriod
	}
	if out.EmptyIdlePersonal <= 0 {
		out.EmptyIdlePersonal = DefaultEmptyIdlePersonal
	}
	if out.EmptyIdlePublic <= 0 {
		out.EmptyIdlePublic = DefaultEmptyIdlePublic
	}
	if out.KickBanTTL <= 0 {
		out.KickBanTTL = DefaultKickBanTTL
	}
	if out.RecentChatsLimit <= 0 {
		out.RecentChatsLimit = DefaultRecentChatsLimit
	}
	if out.MaxSpeedPerSec <= 0 {
		out.MaxSpeedPerSec = DefaultMaxSpeedPerSec
	}
	if out.Now == nil {
		out.Now = time.Now
	}
	return out
}

// RoomActor 是单个房间的运行态实体。
//
// 生命周期：懒加载启动，所有成员离开（含宽限期）并空置超时后由 RoomManager 原子回收。
type RoomActor struct {
	mgr        *RoomManager
	meta       Room
	mapVersion int
	spawn      Vec3
	bounds     Bounds

	mu          sync.Mutex
	peers       map[int64]*peerEntry
	dirty       map[int64]struct{}
	recentChats []ChatBubble
	kickedUntil map[int64]time.Time
	emptySince  time.Time
	tickSeq     int64
	closed      bool

	stopCh chan struct{}
	doneCh chan struct{}
}

func newRoomActor(mgr *RoomManager, meta Room, mapVersion int, spawn Vec3, bounds Bounds) *RoomActor {
	return &RoomActor{
		mgr:         mgr,
		meta:        meta,
		mapVersion:  mapVersion,
		spawn:       spawn,
		bounds:      bounds,
		peers:       make(map[int64]*peerEntry),
		dirty:       make(map[int64]struct{}),
		kickedUntil: make(map[int64]time.Time),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
}

func (r *RoomActor) start() {
	go r.run()
}

func (r *RoomActor) run() {
	defer close(r.doneCh)
	ticker := time.NewTicker(r.mgr.cfg.TickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.stopCh:
			return
		case now := <-ticker.C:
			r.onTick(now)
		}
	}
}

func (r *RoomActor) onTick(now time.Time) {
	var (
		batchFrame []byte
		leftFrames [][]byte
		tryReap    bool
	)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}

	// 1. 清理宽限期超时的断线成员。
	for uid, p := range r.peers {
		if p.offline && !p.graceUntil.IsZero() && now.After(p.graceUntil) {
			delete(r.peers, uid)
			delete(r.dirty, uid)
			leftFrames = append(leftFrames, mustMarshal(map[string]any{
				"type":   "user_left",
				"userId": uid,
				"reason": "timeout",
			}))
		}
	}

	// 2. 合帧广播有变更的实体（10Hz）。
	if len(r.dirty) > 0 {
		r.tickSeq++
		entities := make([]EntitySnapshot, 0, len(r.dirty))
		for uid := range r.dirty {
			if p, ok := r.peers[uid]; ok {
				entities = append(entities, p.entity)
			}
		}
		clear(r.dirty)
		batchFrame = mustMarshal(map[string]any{
			"type":     "state_batch",
			"tick":     r.tickSeq,
			"entities": entities,
		})
	}

	// 3. 检查是否空房超时，准备回收。
	if len(r.peers) == 0 {
		if r.emptySince.IsZero() {
			r.emptySince = now
		}
		idleLimit := r.mgr.cfg.EmptyIdlePersonal
		if r.meta.RoomType == RoomTypePublic {
			idleLimit = r.mgr.cfg.EmptyIdlePublic
		}
		if now.Sub(r.emptySince) >= idleLimit {
			tryReap = true
		}
	} else {
		r.emptySince = time.Time{}
	}

	recipients := r.collectSinksLocked()
	r.mu.Unlock()

	for _, f := range leftFrames {
		broadcastTo(recipients, f)
	}
	if len(batchFrame) > 0 {
		broadcastTo(recipients, batchFrame)
	}
	if tryReap {
		r.mgr.closeIfEmpty(r.meta.RoomKey, r, now)
	}
}

func (r *RoomActor) collectSinksLocked() []ClientSink {
	out := make([]ClientSink, 0, len(r.peers))
	for _, p := range r.peers {
		if !p.offline && p.sink != nil {
			out = append(out, p.sink)
		}
	}
	return out
}

func (r *RoomActor) join(userID int64, avatarHash string, sink ClientSink, now time.Time) (snapshot []byte, joinedFrame []byte, recipients []ClientSink, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, nil, apperr.Errorf(apperr.CodeNotFound, "房间正在关闭，请重试")
	}
	if until, banned := r.kickedUntil[userID]; banned && now.Before(until) {
		return nil, nil, nil, apperr.Errorf(apperr.CodeForbidden, "你已被移出该房间，请稍后再试")
	}

	// 已在房内或宽限期内重连：复用座位与状态。
	if p, ok := r.peers[userID]; ok {
		if !p.offline && p.sink != nil && p.sink != sink {
			p.sink.Close("replaced")
		}
		p.sink = sink
		p.offline = false
		p.graceUntil = time.Time{}
		if p.entity.State == StateReconnecting {
			p.entity.State = StateIdle
		}
		if avatarHash != "" {
			p.entity.AvatarHash = avatarHash
		}
		p.lastMoveAt = now
		r.dirty[userID] = struct{}{}
		r.emptySince = time.Time{}
		return r.buildSnapshotLocked(userID), nil, nil, nil
	}

	// 原子容量检查。
	if len(r.peers) >= r.meta.MaxPlayers {
		return nil, nil, nil, apperr.Errorf(apperr.CodeConflict, "房间已满（上限 %d 人）", r.meta.MaxPlayers)
	}

	ent := EntitySnapshot{
		UserID:     userID,
		Seq:        0,
		State:      StateIdle,
		Pos:        r.spawn,
		RotY:       0,
		AvatarHash: avatarHash,
	}
	r.peers[userID] = &peerEntry{
		userID:     userID,
		sink:       sink,
		entity:     ent,
		lastMoveAt: now,
	}
	r.emptySince = time.Time{}

	snap := r.buildSnapshotLocked(userID)
	joined := mustMarshal(map[string]any{
		"type":   "user_joined",
		"entity": ent,
	})
	rec := make([]ClientSink, 0, len(r.peers))
	for uid, p := range r.peers {
		if uid != userID && !p.offline && p.sink != nil {
			rec = append(rec, p.sink)
		}
	}
	return snap, joined, rec, nil
}

func (r *RoomActor) buildSnapshotLocked(selfUserID int64) []byte {
	entities := make([]EntitySnapshot, 0, len(r.peers))
	for _, p := range r.peers {
		entities = append(entities, p.entity)
	}
	chats := make([]ChatBubble, len(r.recentChats))
	copy(chats, r.recentChats)
	return mustMarshal(map[string]any{
		"type":        "room_snapshot",
		"roomKey":     r.meta.RoomKey,
		"mapKey":      r.meta.MapKey,
		"mapVersion":  r.mapVersion,
		"selfUserId":  selfUserID,
		"entities":    entities,
		"recentChats": chats,
	})
}

func (r *RoomActor) disconnect(userID int64, sink ClientSink, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.peers[userID]
	if !ok || (sink != nil && p.sink != sink) {
		return
	}
	p.offline = true
	p.sink = nil
	p.graceUntil = now.Add(r.mgr.cfg.GracePeriod)
	p.entity.State = StateReconnecting
	r.dirty[userID] = struct{}{}
}

func (r *RoomActor) leave(userID int64, reason string, now time.Time) ([]byte, []ClientSink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.peers[userID]; !ok {
		return nil, nil
	}
	delete(r.peers, userID)
	delete(r.dirty, userID)
	if len(r.peers) == 0 && r.emptySince.IsZero() {
		r.emptySince = now
	}
	if reason == "" {
		reason = "leave"
	}
	frame := mustMarshal(map[string]any{
		"type":   "user_left",
		"userId": userID,
		"reason": reason,
	})
	return frame, r.collectSinksLocked()
}

func (r *RoomActor) kick(operatorID, targetID int64, now time.Time) ([]byte, []ClientSink, ClientSink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.meta.OwnerUserID == nil || *r.meta.OwnerUserID != operatorID {
		return nil, nil, nil, apperr.Errorf(apperr.CodeForbidden, "仅房主可以踢人")
	}
	if operatorID == targetID {
		return nil, nil, nil, apperr.Errorf(apperr.CodeValidationFailed, "不能踢出自己")
	}
	p, ok := r.peers[targetID]
	if !ok {
		return nil, nil, nil, apperr.Errorf(apperr.CodeNotFound, "目标用户不在房间内")
	}
	targetSink := p.sink
	delete(r.peers, targetID)
	delete(r.dirty, targetID)
	r.kickedUntil[targetID] = now.Add(r.mgr.cfg.KickBanTTL)
	if len(r.peers) == 0 && r.emptySince.IsZero() {
		r.emptySince = now
	}
	frame := mustMarshal(map[string]any{
		"type":   "user_left",
		"userId": targetID,
		"reason": "kick",
	})
	return frame, r.collectSinksLocked(), targetSink, nil
}

func (r *RoomActor) move(userID int64, seq int64, state EntityState, pos Vec3, rotY float64, actionID string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.peers[userID]
	if !ok || p.offline {
		return apperr.Errorf(apperr.CodeNotFound, "当前不在房间内")
	}
	if !isFiniteVec3(pos) || !r.bounds.Contains(pos) {
		return apperr.Errorf(apperr.CodeValidationFailed, "坐标超出地图边界")
	}
	if state == "" {
		state = p.entity.State
	}
	if !IsValidState(state) || !CanTransition(p.entity.State, state) {
		return apperr.Errorf(apperr.CodeValidationFailed, "非法状态转移：%s -> %s", p.entity.State, state)
	}
	if !validateMoveSpeed(p.entity.Pos, pos, p.lastMoveAt, now, r.mgr.cfg.MaxSpeedPerSec) {
		return apperr.Errorf(apperr.CodeRateLimited, "移动速度超出上限")
	}
	p.entity.Seq = seq
	p.entity.State = state
	p.entity.Pos = pos
	p.entity.RotY = rotY
	p.entity.ActionID = actionID
	p.lastMoveAt = now
	r.dirty[userID] = struct{}{}
	return nil
}

func (r *RoomActor) emote(userID int64, actionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.peers[userID]
	if !ok || p.offline {
		return apperr.Errorf(apperr.CodeNotFound, "当前不在房间内")
	}
	if !CanTransition(p.entity.State, StateEmoting) {
		return apperr.Errorf(apperr.CodeValidationFailed, "当前状态不可播放动作")
	}
	p.entity.State = StateEmoting
	p.entity.ActionID = actionID
	r.dirty[userID] = struct{}{}
	return nil
}

func (r *RoomActor) addChat(userID int64, body, clientMsgID string, now time.Time) ([]byte, []ClientSink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.peers[userID]; !ok {
		return nil, nil
	}
	msg := ChatBubble{
		UserID:      userID,
		Body:        body,
		ClientMsgID: clientMsgID,
		SentAt:      now,
	}
	r.recentChats = append(r.recentChats, msg)
	limit := r.mgr.cfg.RecentChatsLimit
	if len(r.recentChats) > limit {
		r.recentChats = r.recentChats[len(r.recentChats)-limit:]
	}
	frame := mustMarshal(map[string]any{
		"type":        "chat",
		"userId":      msg.UserID,
		"body":        msg.Body,
		"clientMsgId": msg.ClientMsgID,
		"sentAt":      msg.SentAt,
	})
	return frame, r.collectSinksLocked()
}

func (r *RoomActor) broadcastAvatarChanged(userID int64, avatarHash string) {
	r.mu.Lock()
	p, ok := r.peers[userID]
	if !ok {
		r.mu.Unlock()
		return
	}
	p.entity.AvatarHash = avatarHash
	frame := mustMarshal(map[string]any{
		"type":       "avatar_changed",
		"userId":     userID,
		"avatarHash": avatarHash,
	})
	rec := r.collectSinksLocked()
	r.mu.Unlock()
	broadcastTo(rec, frame)
}

func (r *RoomActor) broadcastMapUpdate(newVersion int, scope string, changed, removed []string, spawn Vec3, bounds Bounds) {
	r.mu.Lock()
	r.mapVersion = newVersion
	r.spawn = spawn
	r.bounds = bounds
	frame := mustMarshal(map[string]any{
		"type":       "map_update",
		"mapId":      r.meta.MapKey,
		"scope":      scope,
		"mapVersion": newVersion,
		"changed":    changed,
		"removed":    removed,
	})
	rec := r.collectSinksLocked()
	r.mu.Unlock()
	broadcastTo(rec, frame)
}

func (r *RoomActor) onlineCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.peers)
}

func (r *RoomActor) isEmptyForReap(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.peers) > 0 || r.emptySince.IsZero() {
		return false
	}
	idleLimit := r.mgr.cfg.EmptyIdlePersonal
	if r.meta.RoomType == RoomTypePublic {
		idleLimit = r.mgr.cfg.EmptyIdlePublic
	}
	return now.Sub(r.emptySince) >= idleLimit
}

func (r *RoomActor) stop() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.stopCh)
	r.mu.Unlock()
	<-r.doneCh
}

// RoomManager 负责全局房间运行态的懒加载、公共房弹性分线、空房回收与并发控制。
type RoomManager struct {
	cfg RoomConfig

	mu      sync.Mutex
	actors  map[string]*RoomActor
	userMap map[int64]string // userID -> 当前所在 roomKey
	stopped bool
}

// NewRoomManager 创建房间管理器。
func NewRoomManager(cfg RoomConfig) *RoomManager {
	return &RoomManager{
		cfg:     cfg.withDefaults(),
		actors:  make(map[string]*RoomActor),
		userMap: make(map[int64]string),
	}
}

// GetOrCreateRoom 在单把锁内原子获取或懒创建房间 Actor。
func (m *RoomManager) GetOrCreateRoom(meta Room, mp Map) (*RoomActor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, apperr.Errorf(apperr.CodeNotFound, "元宇宙服务正在关闭")
	}
	if a, ok := m.actors[meta.RoomKey]; ok {
		return a, nil
	}
	a := newRoomActor(m, meta, mp.CurrentVersion, mp.Spawn, mp.Bounds)
	m.actors[meta.RoomKey] = a
	a.start()
	return a, nil
}

// JoinWithOverflow 进房：若为公共主线 plaza-1 且已满，自动溢出创建分线 plaza-2、plaza-3...。
func (m *RoomManager) JoinWithOverflow(meta Room, mp Map, userID int64, avatarHash string, sink ClientSink) (actor *RoomActor, snapshot, joined []byte, rec []ClientSink, err error) {
	now := m.cfg.Now()

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return nil, nil, nil, nil, apperr.Errorf(apperr.CodeNotFound, "元宇宙服务正在关闭")
	}

	// 全局在线人数上限检查（允许已在房内用户重连）。
	if _, already := m.userMap[userID]; !already && len(m.userMap) >= m.cfg.MaxOnline {
		m.mu.Unlock()
		return nil, nil, nil, nil, apperr.Errorf(apperr.CodeConflict, "元宇宙当前已达在线上限（%d 人）", m.cfg.MaxOnline)
	}

	// 若用户此前在其他房间，先记录旧房间稍后退出。
	var oldRoom *RoomActor
	if prevKey, ok := m.userMap[userID]; ok && prevKey != meta.RoomKey {
		oldRoom = m.actors[prevKey]
	}

	target := m.actors[meta.RoomKey]
	if target == nil {
		target = newRoomActor(m, meta, mp.CurrentVersion, mp.Spawn, mp.Bounds)
		m.actors[meta.RoomKey] = target
		target.start()
	}
	m.mu.Unlock()

	if oldRoom != nil {
		if frame, oldRec := oldRoom.leave(userID, "leave", now); len(frame) > 0 {
			broadcastTo(oldRec, frame)
		}
	}

	snap, joinedFrame, recipients, err := target.join(userID, avatarHash, sink, now)
	if err == nil {
		m.mu.Lock()
		m.userMap[userID] = target.meta.RoomKey
		m.mu.Unlock()
		return target, snap, joinedFrame, recipients, nil
	}

	// 公共房已满时尝试弹性分线（最多探测 20 条分线）。
	if code, ok := apperr.CodeOf(err); meta.RoomType == RoomTypePublic && ok && code == apperr.CodeConflict {
		for idx := 2; idx <= 20; idx++ {
			overflowKey := fmt.Sprintf("plaza-%d", idx)
			overflowMeta := meta
			overflowMeta.RoomKey = overflowKey
			overflowMeta.Title = fmt.Sprintf("主广场 %d 线", idx)

			m.mu.Lock()
			cand := m.actors[overflowKey]
			if cand == nil {
				cand = newRoomActor(m, overflowMeta, mp.CurrentVersion, mp.Spawn, mp.Bounds)
				m.actors[overflowKey] = cand
				cand.start()
			}
			m.mu.Unlock()

			snap, joinedFrame, recipients, err = cand.join(userID, avatarHash, sink, now)
			if err == nil {
				m.mu.Lock()
				m.userMap[userID] = cand.meta.RoomKey
				m.mu.Unlock()
				return cand, snap, joinedFrame, recipients, nil
			}
		}
	}

	return nil, nil, nil, nil, err
}

// GetActor 获取活跃房间运行态句柄（不存在则返回 nil）。
func (m *RoomManager) GetActor(roomKey string) *RoomActor {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actors[roomKey]
}

// ActiveRooms 返回当前所有运行中房间的在线人数快照（包含弹性分线）。
func (m *RoomManager) ActiveRooms() []RoomView {
	m.mu.Lock()
	list := make([]*RoomActor, 0, len(m.actors))
	for _, a := range m.actors {
		list = append(list, a)
	}
	m.mu.Unlock()

	out := make([]RoomView, 0, len(list))
	for _, a := range list {
		out = append(out, RoomView{
			RoomKey:     a.meta.RoomKey,
			RoomType:    a.meta.RoomType,
			MapKey:      a.meta.MapKey,
			OwnerUserID: a.meta.OwnerUserID,
			Title:       a.meta.Title,
			Visibility:  a.meta.Visibility,
			HasPassword: a.meta.PasswordHash != "",
			OnlineCount: a.onlineCount(),
			MaxPlayers:  a.meta.MaxPlayers,
			Active:      true,
		})
	}
	return out
}

// OnlineCount 返回指定房间的当前在线人数。
func (m *RoomManager) OnlineCount(roomKey string) (int, bool) {
	a := m.GetActor(roomKey)
	if a == nil {
		return 0, false
	}
	return a.onlineCount(), true
}

// RoomOfUser 查询用户当前所在房间。
func (m *RoomManager) RoomOfUser(userID int64) *RoomActor {
	m.mu.Lock()
	key, ok := m.userMap[userID]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	a := m.actors[key]
	m.mu.Unlock()
	return a
}

// LeaveUser 让用户主动离开当前房间。
func (m *RoomManager) LeaveUser(userID int64, reason string) {
	m.mu.Lock()
	key, ok := m.userMap[userID]
	if !ok {
		m.mu.Unlock()
		return
	}
	delete(m.userMap, userID)
	a := m.actors[key]
	m.mu.Unlock()

	if a != nil {
		if frame, rec := a.leave(userID, reason, m.cfg.Now()); len(frame) > 0 {
			broadcastTo(rec, frame)
		}
	}
}

// DisconnectUser 标记用户 WS 断线，进入 30s 宽限期保留座位。
func (m *RoomManager) DisconnectUser(userID int64, sink ClientSink) {
	a := m.RoomOfUser(userID)
	if a != nil {
		a.disconnect(userID, sink, m.cfg.Now())
	}
}

// BroadcastMapUpdate 向使用指定 mapKey 的所有活跃房间广播地图版本更新。
func (m *RoomManager) BroadcastMapUpdate(mapKey string, newVersion int, scope string, changed, removed []string, spawn Vec3, bounds Bounds) {
	m.mu.Lock()
	var targets []*RoomActor
	for _, a := range m.actors {
		if a.meta.MapKey == mapKey {
			targets = append(targets, a)
		}
	}
	m.mu.Unlock()

	for _, a := range targets {
		a.broadcastMapUpdate(newVersion, scope, changed, removed, spawn, bounds)
	}
}

// BroadcastAvatarChanged 通知用户当前所在房间其皮肤已切换/被下架。
func (m *RoomManager) BroadcastAvatarChanged(userID int64, avatarHash string) {
	if a := m.RoomOfUser(userID); a != nil {
		a.broadcastAvatarChanged(userID, avatarHash)
	}
}

// closeIfEmpty 在同一把锁内原子检查并回收空房，杜绝进房与关闭竞态。
func (m *RoomManager) closeIfEmpty(roomKey string, expected *RoomActor, now time.Time) {
	m.mu.Lock()
	cur, ok := m.actors[roomKey]
	if !ok || cur != expected {
		m.mu.Unlock()
		return
	}
	if !cur.isEmptyForReap(now) {
		m.mu.Unlock()
		return
	}
	delete(m.actors, roomKey)
	m.mu.Unlock()
	cur.stop()
}

// Shutdown 优雅停止全部活跃房间 Actor。
func (m *RoomManager) Shutdown() {
	m.mu.Lock()
	m.stopped = true
	list := make([]*RoomActor, 0, len(m.actors))
	for k, a := range m.actors {
		list = append(list, a)
		delete(m.actors, k)
	}
	clear(m.userMap)
	m.mu.Unlock()

	for _, a := range list {
		a.stop()
	}
}

func broadcastTo(rec []ClientSink, frame []byte) {
	for _, s := range rec {
		if s != nil {
			s.Send(frame)
		}
	}
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
