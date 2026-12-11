// Package session 是身份域的「会话与鉴权」子域。
//
// 职责边界：
//   - 签发会话（app / admin 两套 scope）
//   - 校验会话（未过期、未吊销、scope 匹配、App 侧 device 匹配）
//   - 吊销会话（登出、单设备顶替、管理台强制下线）
//   - role 三档判定，且**兜底必须 fail-closed**
//
// 不负责：用户是否存在、凭据是否正确、令牌怎么加密。前两者在 login / user，后者在 platform。
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"nongyu-backend-plus/internal/identity"
	"nongyu-backend-plus/internal/platform"
)

// DefaultAppTTL / DefaultAdminTTL 是两套会话的默认有效期。
// App 侧较长（学生不常重登），管理台较短（权限敏感）。
// MaxAppSessions 是 App 侧单用户允许同时在线的最大会话数，超出时踢掉最老的。
const (
	DefaultAppTTL   = 30 * 24 * time.Hour
	DefaultAdminTTL = 12 * time.Hour
	MaxAppSessions  = 5
)

// Service 编排会话生命周期。
type Service struct {
	sessions platform.SessionStore
	users    platform.UserRepo
	clock    platform.Clock
	appTTL   time.Duration
	adminTTL time.Duration
	// cache 是会话的 Redis 副本，可为 nil（则每次直接读权威库）。
	cache *platform.RedisSessionCache
}

// New 构造会话子域服务。
func New(sessions platform.SessionStore, users platform.UserRepo, clock platform.Clock) *Service {
	return &Service{
		sessions: sessions,
		users:    users,
		clock:    clock,
		appTTL:   DefaultAppTTL,
		adminTTL: DefaultAdminTTL,
	}
}

// WithCache 注入会话的 Redis 副本。未注入时行为不变，只是每次鉴权多读一次权威库。
func (s *Service) WithCache(cache *platform.RedisSessionCache) *Service {
	s.cache = cache
	return s
}

// Issued 是一次签发的产物。
type Issued struct {
	SessionID string
	ExpiresAt time.Time
}

// Issue 为某用户签发一条会话。
//
// 策略分 scope 隔离：
//   - App 侧（ScopeApp）：允许最多 MaxAppSessions(5) 台设备同时在线；
//     同 deviceID 重复登录会顶替该设备旧会话，超出上限时踢掉最老的会话。
//   - 管理台（ScopeAdmin）：权限敏感，仍保持严格单会话（登录即踢掉旧会话）。
func (s *Service) Issue(ctx context.Context, userID int64, scope platform.SessionScope, deviceID string) (Issued, error) {
	u, err := s.users.ByID(ctx, userID)
	if platform.IsNotFound(err) {
		return Issued{}, identity.NewError(identity.CodeUnauthorized, "用户不存在")
	}
	if err != nil {
		return Issued{}, identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}
	// 禁用状态独立于登录方式：任何路径签发前都要过这一关。
	if u.Status != platform.UserActive {
		return Issued{}, identity.NewError(identity.CodeUserDisabled, "账号已被禁用")
	}

	if scope == platform.ScopeAdmin {
		// 管理台保持严格单会话：先记下待吊销 ID，PG 吊销后同步给 Redis 打墓碑。
		var oldIDs []string
		if s.cache != nil {
			if active, lerr := s.sessions.ListSessions(ctx, userID, scope, s.clock.Now()); lerr == nil {
				for _, old := range active {
					oldIDs = append(oldIDs, old.ID)
				}
			}
		}
		if _, err := s.sessions.RevokeByUserScope(ctx, userID, scope); err != nil {
			return Issued{}, identity.WrapError(identity.CodeInternal, "吊销旧会话失败", err)
		}
		s.markCacheRevoked(ctx, oldIDs...)
	} else {
		// App 侧支持多设备：同 deviceID 先顶替，剩余超出 MaxAppSessions-1 时踢最老的。
		active, err := s.sessions.ListSessions(ctx, userID, scope, s.clock.Now())
		if err != nil {
			return Issued{}, identity.WrapError(identity.CodeInternal, "查询活跃会话失败", err)
		}
		kept := make([]platform.Session, 0, len(active))
		for _, old := range active {
			if deviceID != "" && old.DeviceID == deviceID {
				if err := s.sessions.Revoke(ctx, old.ID); err != nil {
					return Issued{}, identity.WrapError(identity.CodeInternal, "吊销同设备旧会话失败", err)
				}
				s.markCacheRevoked(ctx, old.ID)
				continue
			}
			kept = append(kept, old)
		}
		// ListSessions 按创建时间倒序，尾部是最老的会话。
		for len(kept) >= MaxAppSessions {
			oldest := kept[len(kept)-1]
			kept = kept[:len(kept)-1]
			if err := s.sessions.Revoke(ctx, oldest.ID); err != nil {
				return Issued{}, identity.WrapError(identity.CodeInternal, "淘汰超限旧会话失败", err)
			}
			s.markCacheRevoked(ctx, oldest.ID)
		}
	}

	ttl := s.appTTL
	if scope == platform.ScopeAdmin {
		ttl = s.adminTTL
	}
	id, err := newSessionID()
	if err != nil {
		return Issued{}, identity.WrapError(identity.CodeInternal, "生成会话标识失败", err)
	}
	expires := s.clock.Now().Add(ttl)
	sess := platform.Session{
		ID:        id,
		UserID:    userID,
		Scope:     scope,
		DeviceID:  deviceID,
		ExpiresAt: expires,
	}
	if err := s.sessions.CreateSession(ctx, sess); err != nil {
		return Issued{}, identity.WrapError(identity.CodeInternal, "写入会话失败", err)
	}
	// 写入 Redis 副本（失败不影响签发：权威库已落盘，下次鉴权回落读 PG 即可）。
	if s.cache != nil {
		_ = s.cache.PutSession(ctx, sess)
	}
	return Issued{SessionID: id, ExpiresAt: expires}, nil
}

// Principal 是通过校验后得到的调用者身份。
type Principal struct {
	UserID    int64
	StudentNo string
	Role      identity.Role
	Scope     platform.SessionScope
	SessionID string
}

// Authenticate 校验会话并返回调用者身份。
//
// 四项校验（缺一不可）：未过期、未吊销、scope 匹配、App 侧 device 匹配。
// 任何一项不满足都返回 CodeSessionExpired，不区分具体原因（避免给攻击者做区分探测）。
func (s *Service) Authenticate(ctx context.Context, sessionID string, scope platform.SessionScope, deviceID string) (Principal, error) {
	sess, err := s.lookupSession(ctx, sessionID)
	if platform.IsNotFound(err) {
		return Principal{}, identity.NewError(identity.CodeSessionExpired, "会话不存在")
	}
	if err != nil {
		return Principal{}, identity.WrapError(identity.CodeInternal, "读取会话失败", err)
	}
	if !sess.Active(s.clock.Now()) {
		return Principal{}, identity.NewError(identity.CodeSessionExpired, "会话已过期或已吊销")
	}
	if sess.Scope != scope {
		return Principal{}, identity.NewError(identity.CodeSessionExpired, "会话 scope 不匹配")
	}
	// App 侧单设备：device 必须与签发时一致（管理台不校验，允许换浏览器）。
	if scope == platform.ScopeApp && sess.DeviceID != deviceID {
		return Principal{}, identity.NewError(identity.CodeSessionExpired, "会话已在其他设备登录")
	}

	u, err := s.users.ByID(ctx, sess.UserID)
	if platform.IsNotFound(err) {
		return Principal{}, identity.NewError(identity.CodeSessionExpired, "会话对应用户已不存在")
	}
	if err != nil {
		return Principal{}, identity.WrapError(identity.CodeInternal, "查询用户失败", err)
	}
	// 账号被禁用后，已签发的会话也要立刻失效。
	if u.Status != platform.UserActive {
		return Principal{}, identity.NewError(identity.CodeUserDisabled, "账号已被禁用")
	}

	return Principal{
		UserID:    u.ID,
		StudentNo: u.StudentNo,
		Role:      u.Role,
		Scope:     scope,
		SessionID: sess.ID,
	}, nil
}

// lookupSession 读会话：Redis 副本优先，未命中回落到权威库并回填缓存。
//
// 安全性：缓存只加速，不参与授权判定——拿到的记录仍要过 Active()、
// scope、device、用户状态这几道检查。缓存里若已有吊销标记，也能正确判定为失效。
func (s *Service) lookupSession(ctx context.Context, sessionID string) (platform.Session, error) {
	if s.cache != nil {
		if cached, err := s.cache.CachedSession(ctx, sessionID); err == nil && cached != nil {
			return *cached, nil
		}
		// 缓存未命中或缓存故障：一律回落权威库，绝不因缓存问题放行或拒绝。
	}
	sess, err := s.sessions.SessionByID(ctx, sessionID)
	if err != nil {
		return platform.Session{}, err
	}
	if s.cache != nil {
		_ = s.cache.PutSession(ctx, sess)
	}
	return sess, nil
}

// Revoke 吊销一条会话（登出）。
//
// 顺序：先写权威库（Postgres），再打 Redis 吊销标记。
// 缓存失败不影响吊销结果——权威库已经是吊销态，最坏情况是该请求多读一次 PG。
func (s *Service) Revoke(ctx context.Context, sessionID string) error {
	if err := s.sessions.Revoke(ctx, sessionID); err != nil {
		return identity.WrapError(identity.CodeInternal, "吊销会话失败", err)
	}
	if s.cache != nil {
		_ = s.cache.MarkRevoked(ctx, sessionID, s.clock.Now())
	}
	return nil
}

// RevokeAll 吊销某用户在某 scope 下的全部会话（管理台踢人、改密后清场）。
func (s *Service) RevokeAll(ctx context.Context, userID int64, scope platform.SessionScope) (int, error) {
	var oldIDs []string
	if s.cache != nil {
		if active, lerr := s.sessions.ListSessions(ctx, userID, scope, s.clock.Now()); lerr == nil {
			for _, row := range active {
				oldIDs = append(oldIDs, row.ID)
			}
		}
	}
	n, err := s.sessions.RevokeByUserScope(ctx, userID, scope)
	if err != nil {
		return 0, identity.WrapError(identity.CodeInternal, "吊销会话失败", err)
	}
	s.markCacheRevoked(ctx, oldIDs...)
	return n, nil
}

// markCacheRevoked 把已吊销的会话同步在 Redis 副本里打上 RevokedAt 墓碑。
// 缓存失败不影响业务结果（PG 权威库已吊销）。
func (s *Service) markCacheRevoked(ctx context.Context, ids ...string) {
	if s.cache == nil || len(ids) == 0 {
		return
	}
	now := s.clock.Now()
	for _, id := range ids {
		if id != "" {
			_ = s.cache.MarkRevoked(ctx, id, now)
		}
	}
}

// Device 是「登录设备」列表里的一条。
//
// 本仓没有独立的 devices 表：App 单设备语义下，一条有效会话 = 一台在线设备。
// DeviceID 是客户端上报的设备标识（登录时随 deviceId 提交）。
type Device struct {
	SessionID string
	DeviceID  string
	CreatedAt time.Time
	ExpiresAt time.Time
	// Current 标记这条是否就是发起本次请求的那条会话。
	//
	// 由服务层算好，客户端不必自己比对 session_id——客户端手里只有令牌，
	// 拿不到会话 id，让它比对等于要求它反解令牌。
	Current bool
}

// Devices 返回该用户在某 scope 下的在线设备（有效会话），当前会话排在最前。
func (s *Service) Devices(ctx context.Context, userID int64, scope platform.SessionScope, currentSessionID string) ([]Device, error) {
	rows, err := s.sessions.ListSessions(ctx, userID, scope, s.clock.Now())
	if err != nil {
		return nil, identity.WrapError(identity.CodeInternal, "读取登录设备失败", err)
	}
	out := make([]Device, 0, len(rows))
	for _, r := range rows {
		out = append(out, Device{
			SessionID: r.ID,
			DeviceID:  r.DeviceID,
			CreatedAt: r.CreatedAt,
			ExpiresAt: r.ExpiresAt,
			Current:   r.ID == currentSessionID,
		})
	}
	// 当前设备排最前：客户端「登录设备」页的第一行应当是「本机」。
	// 用稳定排序，其余仍保持仓储给的「新在前」顺序。
	sortDevicesCurrentFirst(out)
	return out, nil
}

// sortDevicesCurrentFirst 把 Current=true 的那条挪到最前，其余相对顺序不变。
func sortDevicesCurrentFirst(list []Device) {
	for i := 1; i < len(list); i++ {
		if list[i].Current && !list[i-1].Current {
			cur := list[i]
			copy(list[1:i+1], list[0:i])
			list[0] = cur
			return
		}
	}
}

// KickOther 踢掉「除当前会话外」的全部设备，返回实际踢掉条数。
//
// 为什么不是「按设备 id 踢」：App 是单设备语义，登录新设备时旧会话已被顶替，
// 列表里除当前那条外本来就不该有别的；用户点「其他设备下线」想要的语义是
// 「把现在不在我手上的一切都清掉」，按 id 踢反而要客户端为每台设备发一次请求。
//
// 必须保留当前会话：用 RevokeAll 会把用户自己一并踢下线（表现为
// 「点了一下踢下线，结果自己也退出登录了」）。
func (s *Service) KickOther(ctx context.Context, userID int64, scope platform.SessionScope, currentSessionID string) (int, error) {
	if currentSessionID == "" {
		return 0, identity.NewError(identity.CodeUnauthorized, "缺少当前会话")
	}
	var otherIDs []string
	if s.cache != nil {
		if active, lerr := s.sessions.ListSessions(ctx, userID, scope, s.clock.Now()); lerr == nil {
			for _, row := range active {
				if row.ID != currentSessionID {
					otherIDs = append(otherIDs, row.ID)
				}
			}
		}
	}
	n, err := s.sessions.RevokeOthers(ctx, userID, scope, currentSessionID)
	if err != nil {
		return 0, identity.WrapError(identity.CodeInternal, "踢下线失败", err)
	}
	s.markCacheRevoked(ctx, otherIDs...)
	return n, nil
}

// KickSession 按会话 id 踢掉一台设备，返回受影响条数（0 表示该会话不属于本人或已失效）。
//
// 归属校验在 SQL 里用 user_id 一起过滤，而不是先读再判：先读再判会留下
// 「读完之后被吊销」的窗口，而带了 user_id 的 UPDATE 天然没有这个窗口。
func (s *Service) KickSession(ctx context.Context, userID int64, scope platform.SessionScope, sessionID, currentSessionID string) (int, error) {
	if sessionID == "" {
		return 0, identity.NewError(identity.CodeUnauthorized, "会话 id 不能为空")
	}
	if sessionID == currentSessionID {
		// 踢自己走「登出」：语义不同（登出会连带清学校凭据），不能悄悄替用户做。
		return 0, identity.NewError(identity.CodeConflict, "不能用踢下线结束当前设备，请使用退出登录")
	}
	n, err := s.sessions.RevokeOne(ctx, userID, scope, sessionID)
	if err != nil {
		return 0, identity.WrapError(identity.CodeInternal, "踢下线失败", err)
	}
	if n > 0 {
		s.markCacheRevoked(ctx, sessionID)
	}
	return n, nil
}

// RequireRole 判定调用者是否满足最低角色要求。
//
// **fail-closed**：角色未知、不合法、则不满足要求——绝不放行。
// 这条规则来自知识库《占位兜底实现会让权限判定静默放行》里那次真实越权事故。
func RequireRole(p Principal, min identity.Role) error {
	if !p.Role.Valid() || !min.Valid() {
		return identity.NewError(identity.CodeForbidden, "权限判定失败（角色未知）")
	}
	if p.UserID == 0 {
		return identity.NewError(identity.CodeUnauthorized, "调用者身份未知")
	}
	if p.Role < min {
		return identity.NewError(identity.CodeForbidden, "权限不足")
	}
	return nil
}

func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
