package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/school"
)

// 认证与限流：框架适配层把「已验证身份」写进 gin.Context，业务域只从 context 取，
// 绝不再信任请求体/query 里的 userID（ADR-0001 第 1/4 条）。
//
// 骨架期用 HMAC-SHA256 签名的自包含令牌（userID + 过期时刻），密钥来自 config；
// 生产可替换为 JWT/OIDC 验签，只要继续往 CtxUserID 写同一个 key，业务域零改动。

// CtxUserID 是认证中间件写入 gin.Context 的身份键（与业务域共享同一契约）。
const CtxUserID = school.CtxUserID

// TokenVerifier 签发并验证自包含令牌。
type TokenVerifier struct {
	key   []byte
	clock platform.Clock
}

// NewTokenVerifier 用配置密钥构造验签器。
func NewTokenVerifier(key string, clock platform.Clock) *TokenVerifier {
	return &TokenVerifier{key: []byte(key), clock: clock}
}

type tokenClaims struct {
	UserID    string `json:"sub"`
	ExpiresAt int64  `json:"exp"`
}

// Issue 签发一枚令牌（供登录成功后的鉴权服务或测试使用）。
func (v *TokenVerifier) Issue(userID string, expiresAt time.Time) string {
	claims, _ := json.Marshal(tokenClaims{UserID: userID, ExpiresAt: expiresAt.Unix()})
	payload := base64.RawURLEncoding.EncodeToString(claims)
	mac := v.sign(payload)
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac)
}

func (v *TokenVerifier) sign(payload string) []byte {
	m := hmac.New(sha256.New, v.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Verify 校验签名与过期时刻，返回 userID；任何异常都返回错误。
func (v *TokenVerifier) Verify(token string) (string, error) {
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
	var claims tokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil || claims.UserID == "" {
		return "", errInvalidToken
	}
	if claims.ExpiresAt <= v.clock.Now().Unix() {
		return "", errInvalidToken
	}
	return claims.UserID, nil
}

var errInvalidToken = &authError{"invalid or expired token"}

type authError struct{ msg string }

func (e *authError) Error() string { return e.msg }

// AuthMiddleware 拒绝缺少/无效凭证的请求，并把已验证身份写入 context。
// 请求体或 query 里的 userID 一律不读取、不生效。
func AuthMiddleware(verifier *TokenVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 免认证请求：取得身份类 + 公开可读内容（仅 GET）。
		// 与 RevocableAuthMiddleware 共用同一个 AllowedWithoutAuth，
		// 避免两份清单漂移（评审 M5）。
		if AllowedWithoutAuth(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		hdr := c.GetHeader("Authorization")
		if !strings.HasPrefix(hdr, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized"})
			return
		}
		userID, err := verifier.Verify(strings.TrimPrefix(hdr, "Bearer "))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized"})
			return
		}
		c.Set(CtxUserID, userID)
		c.Next()
	}
}

// RateLimiter 是按用户滑动窗口限流器。
type RateLimiter struct {
	mu     sync.Mutex
	clock  platform.Clock
	limit  int
	window time.Duration
	hits   map[string][]time.Time
	// calls 是累计调用次数，用于分摊全表清扫的开销。
	//
	// 用计数器而不是时间间隔：按次数驱动的清扫不依赖时钟精度，
	// 也天然与流量成正比——流量大时清扫更频繁，恰好是需要的。
	calls uint64
}

// rateLimitSweepEvery 是「每多少次调用做一次全局清扫」。
//
// 512 是折中：太小则清扫本身成了热点（每次都要遍历 map），
// 太大则扫描器留下的垃圾 key 会积累。按 60/min 的默认限额，
// 512 次调用大约对应几十个活跃客户端的一分钟的流量。
const rateLimitSweepEvery = 512

// SetLimit 热改限流阈值。
//
// 只改「未来还允许多少次」，不清空已记录的命中——清空会让攻击者
// 「改一下配置就重置配额」，虽然改配置本来就要管理员权限，
// 但少一个需要解释的行为总是好的。阈值调小时，已有的命中会立刻生效。
func (l *RateLimiter) SetLimit(limit int) {
	if limit <= 0 {
		return // 非法值忽略：宁可用旧值，也不要把限流关掉
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
}

// Limit 返回当前阈值（运维核对用）。
func (l *RateLimiter) Limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// NewRateLimiter 构造限流器：每 window 内最多 limit 次（按用户独立计数）。
func NewRateLimiter(clock platform.Clock, limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{clock: clock, limit: limit, window: window, hits: make(map[string][]time.Time)}
}

// Allow 判断该用户本次请求是否放行，并记录一次命中。
//
// ## 为什么要顺手清扫 map 的 key
//
// 未认证请求按客户端 IP 计数（见 RateLimitMiddleware）。`hits` 的 key 一旦
// 出现就**永不删除**的话，任何扫描器扫一遍、或 IPv6 客户端换个前缀，
// 都会永久留下一个 map 条目 + 一个 []time.Time。这是无上限增长，
// 最终 OOM——而这条路径完全对外可达（/identity/login 等免认证路径）。
//
// 做法：每清扫若干个 key 就顺带删掉整条已过期的记录。不必每次都全表扫，
// 分摊到各次调用的成本可以忽略。
func (l *RateLimiter) Allow(userID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	cutoff := now.Add(-l.window)

	// 每 N 次调用做一次全局清扫，把「曾经出现但已无有效命中」的 key 删掉。
	l.calls++
	if l.calls%rateLimitSweepEvery == 0 {
		for k, ts := range l.hits {
			if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
	}

	prev := l.hits[userID]
	kept := prev[:0]
	for _, t := range prev {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.limit {
		l.hits[userID] = kept
		return false
	}
	// 超限时不新增 key：被拒的请求不该让 map 继续长。
	l.hits[userID] = append(kept, now)
	return true
}

// RateLimitMiddleware 限流：已认证按身份计数，未认证按客户端 IP 计数。
//
// 必须挂在鉴权中间件之后。早期实现在 userID 为空时直接返回 429——
// 那会把**登录请求本身**也挡掉（登录时当然还没有身份），等于谁也进不来。
// 现在未认证请求按 IP 单独计数，既能防登录爆破，又不至于把人挡在门外。
func RateLimitMiddleware(limiter *RateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.Path == "/healthz" {
			// 健康探针不计入限流，避免探活把配额打满。
			//
			// 这里**刻意不用 IsPublicPath**：限流豁免与「是否需要认证」是两件事。
			// 若照搬公开路径，"登录/发验证码"也会绕过限流，反而削弱防刷（评审 M5 的反面）。
			c.Next()
			return
		}
		key := c.GetString(CtxUserID)
		if key == "" {
			// 未认证：按 IP 计数，并加前缀与已认证身份区分开。
			key = "ip:" + c.ClientIP()
		}
		if !limiter.Allow(key) {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"code": "rate_limited"})
			return
		}
		c.Next()
	}
}
