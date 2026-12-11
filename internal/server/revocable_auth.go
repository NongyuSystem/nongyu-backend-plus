package server

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/model"
	"nongyu-backend-plus/internal/school"
)

// 可吊销的鉴权中间件。
//
// 与旧的 AuthMiddleware 的区别：旧令牌是**自包含**的（验签即放行，无法踢人）；
// 这里的令牌只携带 session_id，验签后还必须**查会话**确认未过期、未吊销、
// scope 与设备匹配。代价是每次请求多一次会话查询（走 Redis 副本，miss 回落 PG）。
//
// 安全要点：
//   - 会话查询出错一律 fail-closed（401/503），绝不放行；
//   - 身份只写入 context，业务域不信任请求体/query 里的任何身份字段。

const (
	// CtxStudentNo 是认证后写入的学号。
	CtxStudentNo = "authenticatedStudentNo"
	// CtxRole 是认证后写入的角色（int）。
	CtxRole = "authenticatedRole"
	// CtxSessionID 是认证后写入的会话标识。
	CtxSessionID = "authenticatedSessionID"
)

// CurrentUserID 从 gin.Context 读取当前调用者 userID（int64）。
func CurrentUserID(c *gin.Context) (int64, bool) {
	s := c.GetString(CtxUserID)
	if s == "" {
		return 0, false
	}
	var v int64
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + int64(ch-'0')
	}
	return v, true
}

// CurrentSessionID 从 gin.Context 读取当前会话标识。
func CurrentSessionID(c *gin.Context) (string, bool) {
	s := c.GetString(CtxSessionID)
	return s, s != ""
}

// CurrentRole 从 gin.Context 读取当前角色。
func CurrentRole(c *gin.Context) (int, bool) {
	v, ok := c.Get(CtxRole)
	if !ok {
		return 0, false
	}
	r, ok := v.(int)
	return r, ok
}

// ErrSessionInactive 表示会话不存在、已过期或已吊销。
var ErrSessionInactive = errors.New("server: session inactive")

// SessionInfo 是会话解析后的最小信息。
type SessionInfo struct {
	UserID    int64
	StudentNo string
	Role      int
	DeviceID  string
	// Scope 是该会话所属的范围（app / admin）。
	//
	// 它是「这套令牌当初是给谁签的」这一事实，与 Role（用户是谁）是两件事：
	// 一个管理员用 App 登录拿到的是 scope=app 的会话，不该凭它进管理台。
	// 零值表示解析器没有提供该信息——此时**按 admin 门槛校验时视为不合格**
	// （fail-closed），见 RevocableAuthMiddleware 里的说明。
	Scope platform.SessionScope
}

// SessionResolver 把 session_id 解析成一个有效会话。
// 实现负责：查会话（缓存优先）、校验过期与吊销、查用户状态。
type SessionResolver interface {
	ResolveSession(ctx context.Context, sessionID string) (SessionInfo, error)
}

// Scope 是中间件服务的会话范围。
type Scope = platform.SessionScope

const (
	ScopeApp   = platform.ScopeApp
	ScopeAdmin = platform.ScopeAdmin
)

// sessionClaims 是令牌载荷：只放 session_id 与过期时刻。
type sessionClaims struct {
	SessionID string `json:"sid"`
	ExpiresAt int64  `json:"exp"`
}

// IssueSession 签发一枚只带 session_id 的令牌。
func (v *TokenVerifier) IssueSession(sessionID string, expiresAt time.Time) string {
	claims, _ := json.Marshal(sessionClaims{SessionID: sessionID, ExpiresAt: expiresAt.Unix()})
	payload := base64.RawURLEncoding.EncodeToString(claims)
	return payload + "." + base64.RawURLEncoding.EncodeToString(v.sign(payload))
}

// parseSession 校验签名与自身过期时刻，返回 session_id。
// 注意：这里只验「令牌没被篡改且未过期」，**不代表会话仍然有效**——那要查会话存储。
func (v *TokenVerifier) parseSession(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return "", errInvalidToken
	}
	wantMAC, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(v.sign(parts[0]), wantMAC) {
		return "", errInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", errInvalidToken
	}
	var claims sessionClaims
	if err := json.Unmarshal(raw, &claims); err != nil || claims.SessionID == "" {
		return "", errInvalidToken
	}
	if claims.ExpiresAt <= v.clock.Now().Unix() {
		return "", errInvalidToken
	}
	return claims.SessionID, nil
}

// publicPaths 是**不需要已认证身份**的「取得身份类」路径（无尾斜杠形式）。
//
// 注意它与 publicReadablePaths 的分工：这里是「登录、发验证码、健康探针」
// ——这些端点的作用本身就是取得身份或探活，要求先有身份会成为鸡生蛋问题。
// 业务侧的**公开可读内容**（公告/帖子列表与详情）不放在这里，放
// publicReadablePaths。两份清单语义不同，但**共用同一个判定入口**
// IsPublicPath，避免「三处清单各自为政（评审 M5/N6）」重演。
//
// 注意不要在这里加尾斜杠——匹配规则是「精确相等 or 以 p+"/" 为前缀」，
// 这样 "/identity/login" 既能命中自己，也能命中 "/identity/login/admin"。
//
// 登录端点必须在这里：它们的作用就是「取得一个身份」，若也要求先有身份，
// 就成了永远进不去的鸡生蛋问题（实测过：全局中间件会把登录请求拦成 401）。
// 登出不在名单里——登出需要先有会话才有意义。
//
// `/status` **刻意不在此清单**：它返回 objectStore/storage/breaker/依赖健康/
// 埋点计数等内部配置，免认证可读等于把基础设施测绘面公开给任意外部调用方。
// 需要免签免认证的存活探针只有 `/healthz`（只报进程可达、不探下游、不含内部字段）；
// 运维要看真实依赖状态请用带签名 + 有效会话的 `/status`。
var publicPaths = []string{
	"/healthz",
	"/identity/login",    // 四种登录方式（含 /identity/login/admin）
	"/identity/mailcode", // 发送验证码
	"/identity/register", // 独立注册入口
	// 解冻账号：冻结会把该用户的**全部会话**吊销，此时他手上没有任何可用令牌；
	// 若解冻也要求会话，冻结就成了不可逆操作（等价于注销）。
	// 它靠请求体里的「学号 + 密码」证明身份，与 /identity/login 同一性质：
	// 都是「没有身份时用凭据换取一个身份状态」。
	// 仍然要求 NY1 请求签名（中间件顺序：签名在鉴权之前），因此不是对公网裸奔。
	"/identity/unfreeze",
}

// publicReadablePaths 是**公开可读的业务内容**路径（无尾斜杠形式）。
//
// 与 publicPaths 的区别是语义而不是机制：这里装的是「产品上允许未登录读者
// 查看的内容」，不是「取得身份」的入口。分开维护的理由是两者会朝不同方向
// 演化——内容侧会随业务增加（以后可能还有公开的帖子板块），身份侧只在
// 登录方式变化时动；混在一张表里会让「这张表到底代表什么」越来越模糊。
//
// 清单严格受限：只有 map #43 子票 #46 Q1 定下的 5 个只读端点，加上
// issue #53 皮肤下发的 3 个只读端点（/skins/current、详情、包体）。
// 皮肤是全局单指针下发、不含用户私有数据，且 ADR-0006 要求客户端
// 「首帧之后」才拉取——此时设备可能尚未登录，故必须免用户会话。
// 写操作（上传 / 激活）一律在 /admin/* 下，不在此列。
//
// 前导斜杠与匹配规则由 IsPublicPath 统一处理；新增条目时**不要**加尾斜杠。
// publicReadablePaths 是「公开可读业务内容」路径（无尾斜杠形式）。
//
// **当前为空**（2026-11-23 维护者决定：基本所有业务都要认证）。
//
// 历史上这里放过 /announcements、/posts、/skins 等，现在全部移除：
// 业务数据（含公告、帖子、皮肤包体）一律要求会话。
//
// 为什么保留这个空清单而不是把整段机制删掉：
//  1. 判定入口 AllowedWithoutAuth 仍要同时考虑 publicPaths（身份获取类），
//     删掉 publicReadablePaths 会让那部分逻辑也要改，改动面不必要地扩大；
//  2. 以后若真有「无需登录的公开内容」（如落地页公告），加一行即可，
//     不用重新设计机制。
//
// 注意：这里**不能**加 /healthz 或 /identity/*——那些属于 publicPaths
// （取得身份类 / 探活），有各自语义。往这里加会造成「同一个端点被两张
// 清单共同管理」，正是评审 M5/N6 要避免的「三处清单各自为政」。
var publicReadablePaths = []string{}

// IsPublicPath 判断一个请求路径是否属于**取得身份类**的免认证路径。
//
// 只看 publicPaths，不看 publicReadablePaths：内容侧的公开可读还需要
// 叠加 HTTP 方法（见 IsPublicReadable）。中间件真正使用的是
// AllowedWithoutAuth（两者的并），不要直接拿 IsPublicPath 当「免认证」结论。
func IsPublicPath(path string) bool {
	return hasPathPrefix(publicPaths, path)
}

// IsPublicReadable 判断这次请求是否是「公开可读业务内容」的读取。
//
// **必须叠加方法维度**，否则会出现一个严重的安全漏洞：`publicReadablePaths`
// 里有 "/posts"，而 `/posts/attachments`（上传，写操作）、`/posts/42/replies`
// （留言）、`/posts/42/like`（点赞）全都落在 "/posts/" 前缀下——只按路径判定
// 会把它们一起豁免掉鉴权。这个漏洞在实现期由
// TestIsPublicPath_StillRequiresAuth 抓到。
//
// 因此这里限定：只有 GET / HEAD 才算「公开可读」。写操作一律要求会话，
// 与 Spec 的「公开读 5 端点」表述一致（那里说的是**只读**端点）。
func IsPublicReadable(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	return hasPathPrefix(publicReadablePaths, path)
}

// AllowedWithoutAuth 是「这次请求是否需要已认证身份」的**唯一**判定入口。
//
// 两个中间件（RevocableAuthMiddleware / AuthMiddleware）都只调它一次，
// 不各自维护清单，避免「三处清单各自为政（评审 M5/N6）」重演。
func AllowedWithoutAuth(method, path string) bool {
	return IsPublicPath(path) || IsPublicReadable(method, path)
}

// hasPathPrefix 是两张清单共用的匹配规则：精确相等，或以 p+"/" 为前缀。
//
// 刻意不用裸 HasPrefix(path, p)，否则 "/identity/login" 会误命中
// "/identity/loginx"；也刻意不在这里处理尾斜杠——清单里不该出现尾斜杠。
func hasPathPrefix(list []string, path string) bool {
	for _, p := range list {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// RevocableAuthMiddleware 校验可吊销会话，并把身份写入 context。
//
// requiredScope 决定「这套中间件接受哪一类会话」：
//   - ScopeApp（默认/零值）：接受 App 会话。为兼容既有装配与测试，
//     **不强制**会话必须标记为 app —— 只要求会话本身有效。
//   - ScopeAdmin：**必须**是 admin 会话。这是管理台的第二道门：管理员用
//     App 登录拿到的 app 会话进不来（map #43 子票 #46 Q2）。
//
// 早期版本把这个参数写成 `_` 忽略掉了，于是「admin 会话」这一层从未被校验，
// 管理端点只靠 role 门槛把关 —— 那意味着任何管理员的 App 会话都能进管理台。
// 现在按 requiredScope 真正判定；会话没带 scope 信息时对 admin 门槛一律拒绝
// （fail-closed）。
func RevocableAuthMiddleware(verifier *TokenVerifier, resolver SessionResolver, requiredScope Scope) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 免认证端点：取得身份类（健康探针、登录、发验证码）+ 公开可读内容
		// （公告/帖子的 GET）。后者已叠加方法维度，写操作不会被误放行。
		//
		// 但「免认证」不等于「一定没有身份」：公开列表上有 mine=true 这类
		// 依赖会话的过滤（我的帖子），此时必须知道「谁在请求」。
		// 所以这里对**带了令牌**的请求做一次**尽力而为**的解析：
		//   - 令牌有效 → 写入 context，mine 才能工作；
		//   - 未带令牌 / 令牌无效 / 会话已撤销 → **仍然匿名放行**，不报错。
		// 后者是关键：公开列表不该因为客户端持有一个过期令牌就整页打不开。
		// 需要身份的分支（mine）在 handler 里自己 fail-closed 成 401。
		if AllowedWithoutAuth(c.Request.Method, c.Request.URL.Path) {
			if hdr := c.GetHeader("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
				if sid, err := verifier.parseSession(strings.TrimPrefix(hdr, "Bearer ")); err == nil {
					if info, rerr := resolver.ResolveSession(c.Request.Context(), sid); rerr == nil {
						c.Set(CtxUserID, formatInt64(info.UserID))
						c.Set(CtxStudentNo, info.StudentNo)
						c.Set(CtxRole, info.Role)
						c.Set(CtxSessionID, sid)
					}
				}
			}
			c.Next()
			return
		}
		hdr := c.GetHeader("Authorization")
		if !strings.HasPrefix(hdr, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized"})
			return
		}
		sessionID, err := verifier.parseSession(strings.TrimPrefix(hdr, "Bearer "))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized"})
			return
		}

		info, rerr := resolver.ResolveSession(c.Request.Context(), sessionID)
		if rerr != nil {
			// 会话无效 → 401；其它故障 → 503。
			// 两者都**不放行**（fail-closed），但要让调用方与运维能区分。
			if errors.Is(rerr, ErrSessionInactive) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "session_expired"})
				return
			}
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"code": "auth_unavailable"})
			return
		}

		// admin 门槛：必须是 admin 会话。
		//
		// 会话没带 scope（零值）时一律拒绝：宁可让一个本该进来的管理员
		// 重新登录一次，也不能让 app 会话混进管理台。这条 fail-closed
		// 与 RequireRole 的取向一致。
		if requiredScope == ScopeAdmin && info.Scope != ScopeAdmin {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"code":    "forbidden",
				"message": "需要管理台会话",
			})
			return
		}

		c.Set(CtxUserID, formatInt64(info.UserID))
		c.Set(CtxStudentNo, info.StudentNo)
		c.Set(CtxRole, info.Role)
		c.Set(CtxSessionID, sessionID)
		c.Next()
	}
}

// SessionStoreResolver 是基于 platform.SessionStore 的解析器实现。
// 只用权威库；若需要缓存加速，包一层 Redis 查询即可（见 identity/session）。
type SessionStoreResolver struct {
	sessions platform.SessionStore
	users    platform.UserRepo
	clock    platform.Clock
	// cache 是会话的 Redis 副本（可选）。
	//
	// 为什么需要：ResolveSession 在每个已认证请求上跑，原本要打 2 次 PG
	// （会话 + 用户）。连接池只有 25 条，1000 人抢活动时这里就是吞吐瓶颈。
	//
	// **安全性要点**：缓存只用于「读会话是否有效」，且 MarkRevoked 会在
	// 缓存里写吊销标记（不删 key，避免与「未命中」混淆）。所以吊销后
	// 缓存命中拿到的也是 revoked 状态，不会复活。
	cache SessionCache
}

// SessionCache 是会话缓存的窄接口（只依赖需要的方法）。
//
// 用窄接口而不是直接依赖 *RedisSessionCache：本包不该 import 具体实现，
// 测试也能注入替身。
type SessionCache interface {
	// CachedSession 读缓存；未命中返回 (nil, nil)——调用方应回落 PG。
	CachedSession(ctx context.Context, id string) (*model.Session, error)
}

// NewSessionStoreResolver 构造解析器。
//
// users 是**必填**：校验「账号是否被禁用」必须在鉴权路径上，不能省略。
// 早期版本把它做成可选注入，结果运行期在鉴权中间件里空指针 panic ——
// 依赖缺失应该在装配期就失败，而不是在第一个请求进来时崩。
func NewSessionStoreResolver(sessions platform.SessionStore, users platform.UserRepo, clock platform.Clock) *SessionStoreResolver {
	if clock == nil {
		clock = platform.NewRealClock()
	}
	return &SessionStoreResolver{sessions: sessions, users: users, clock: clock}
}

// WithSessionCache 注入会话缓存（可选）。返回自身便于链式调用。
//
// 不注入时行为与之前完全一致（每请求 2 次 PG）。注入后会话查询走 Redis，
// 未命中才回落 PG——这是 1000 人并发时的关键吞吐改善。
func (r *SessionStoreResolver) WithSessionCache(cache SessionCache) *SessionStoreResolver {
	r.cache = cache
	return r
}

// ResolveSession 实现 SessionResolver：查会话 → 判活跃 → 查用户 → 判状态。
//
// 会话查询先尝试 Redis 缓存（若已注入），未命中再回落 PG。
// 用户查询每次都打 PG——账号是否被禁用必须实时，不能靠缓存，
// 那是「封号后还能继续用」的安全边界。
func (r *SessionStoreResolver) ResolveSession(ctx context.Context, sessionID string) (SessionInfo, error) {
	sess, err := r.loadSession(ctx, sessionID)
	if platform.IsNotFound(err) {
		return SessionInfo{}, ErrSessionInactive
	}
	if err != nil {
		return SessionInfo{}, err
	}
	if !sess.Active(r.clock.Now()) {
		return SessionInfo{}, ErrSessionInactive
	}
	u, err := r.users.ByID(ctx, sess.UserID)
	if platform.IsNotFound(err) {
		return SessionInfo{}, ErrSessionInactive
	}
	if err != nil {
		return SessionInfo{}, err
	}
	// 账号被禁用后，已签发的会话立刻失效。
	if u.Status != platform.UserActive {
		return SessionInfo{}, ErrSessionInactive
	}
	return SessionInfo{
		UserID:    u.ID,
		StudentNo: u.StudentNo,
		Role:      int(u.Role),
		DeviceID:  sess.DeviceID,
		Scope:     sess.Scope,
	}, nil
}

// loadSession 先尝试缓存，未命中回落 PG。
//
// 缓存故障（Redis 挂了）时**直接回落 PG**，不报错——鉴权不该因为
// 缓存不可用而失败，那会把「缓存故障」放大成「全站无法登录」。
func (r *SessionStoreResolver) loadSession(ctx context.Context, sessionID string) (platform.Session, error) {
	if r.cache != nil {
		if cached, err := r.cache.CachedSession(ctx, sessionID); err == nil && cached != nil {
			return *cached, nil
		}
		// err != nil 或 cached == nil 都继续回落：
		// 前者是缓存故障，后者是未命中，两者的正确处理都是查权威源。
	}
	return r.sessions.SessionByID(ctx, sessionID)
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

var _ = school.CtxUserID // 身份键与业务域共享同一契约
