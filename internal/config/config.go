// Package config 负责从环境变量读取并校验启动时配置。
//
// 全部配置项集中在此定义与校验，**禁止在业务包里直接读 os.Getenv**
// （否则「配了什么、缺了会怎样」会散落到各处，无法在启动期一次性拦住坏配置）。
// 生产/预发布的关键项由 Load() 强校验（如 AUTH_KEY、TICKET_KEY），dev 走显式开关。
package config

import (
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

const placeholderTicketKey = "dev-only-placeholder-key-change-me"

// minProductionTicketKeyLen 是 prod 环境 TICKET_KEY 的最小长度（字节）。
// 密钥经 SHA-256 派生为 AES-256 密钥，但弱口令仍易被字典攻击，故设下限。
const minProductionTicketKeyLen = 32

// minProductionAuthKeyLen 是 prod 环境 AUTH_KEY（会话令牌 HMAC 密钥）的最小长度。
// 它直接决定令牌能否被穷举伪造：1 字节密钥等于任意人都能给自己签发任意用户的
// 会话令牌。TICKET_KEY 与 APP_SIGNING_KEYS 早有下限，唯独 AUTH_KEY 漏了，
// 生产强校验因此留了个「全校验通过但签名密钥可被暴破」的缺口。
const minProductionAuthKeyLen = 32

// Config 是进程启动所需的全部外部配置。
// 约定：所有字段都有安全默认值，保证无 .env 时也能直接 go run 起一个健康检查服务。
type Config struct {
	// Addr 是 HTTP 监听地址，形如 ":8080"。
	Addr string
	// AppEnv 是运行环境标识（dev / staging / prod），仅用于日志与行为开关。
	AppEnv string
	// LogLevel 控制进程日志（slog）的最低级别：debug / info / warn / error。
	//
	// 默认 info。放这里的理由：排查问题时常需要临时开 debug，
	// 若写死在 main.go 就只能改代码重新发版。
	// 但**生产不要长期开 debug**——日志量会显著上升。
	LogLevel string
	// ShutdownTimeoutSec 是优雅关停等待在途请求的最长秒数。
	ShutdownTimeoutSec int

	// 出站限流：限制后端主动打学校系统（教务换票 / CAS 三跳）的频率。
	//
	// 这是「防被学校判定为异常用户」的防线——该风险**不可逆**（被封没有
	// 自助解封手段），所以宁可保守。缓存只能挡重复请求，挡不住
	// 「查很多不同数据」，所以必须单独限。
	//
	// 两个维度：单学号（防单账号刷）与全局（防总量异常）。
	OutboundPerUserLimit     int
	OutboundPerUserWindowMin int
	OutboundGlobalLimit      int
	OutboundGlobalWindowMin  int
	// TicketKey 是 Cipher 实现对票据做封装所用的密钥。
	// 生产必须显式配置；缺项时回落到仅用于本地开发的占位值（保证无 .env 也能起服务）。
	TicketKey string
	// HTTPTimeoutSec 是出站请求（HTTPDoer 实现层）的单次超时秒数。
	HTTPTimeoutSec int
	// HTTPAllowlist 是出站目标白名单，逗号分隔的主机名列表。
	// 完整强制策略由 HTTPDoer 实现层落地；缺项时为空（骨架期不强制）。
	HTTPAllowlist string
	// HTTPAllowPrivateHosts 是允许解析到内网地址的白名单主机（逗号分隔，仍需在
	// HTTPAllowlist 内）。校园网分域 DNS 下学校域名解析为 10.x 时显式登记；
	// 未登记主机解析到私网仍按 SSRF 拒绝。
	HTTPAllowPrivateHosts string
	// HTTPEnforce 是否启用出站闸口强制（白名单/超时/302/Set-Cookie）。
	// 缺省 false 保留骨架期 mock 行为；生产装配显式置 true。
	HTTPEnforce bool
	// AccelEnabled 是否启用免密换票加速路径（#17）。
	// 门户 appid 免密能力未验证，缺省 false；真实手工验收通过前不得置 true。
	AccelEnabled bool
	// AuthKey 是认证令牌 HMAC 签名密钥。生产必须显式配置（强校验）。
	// 空值表示「不挂认证中间件」，仅供本地开发与单测使用。
	AuthKey string
	// AppSigningKeys 是 Android 请求签名密钥（kid → 原始 HMAC 密钥）。
	// 证明「请求来自持有密钥的客户端」，与 AuthKey 的「用户是谁」分开。
	// 空表示不挂签名中间件（仅本地开发）。prod 必须非空。见 ADR-0003。
	AppSigningKeys map[string][]byte
	// AllowInsecureDev 是**仅 dev 生效**的显式开关：开启后允许 AUTH_KEY 为空时
	// 仍不挂认证中间件（仅限本地开发，会打显眼 WARN）。
	// 生产环境此开关无效（prod 下 AUTH_KEY 为空一律由 Load() 强校验拦住）。
	// 缺此项时 dev 下 AUTH_KEY 为空会在 app.New 阶段被拒绝装配，避免「无认证」悄悄发生。
	AllowInsecureDev bool
	// HTTPReadTimeoutSec / HTTPWriteTimeoutSec / HTTPIdleTimeoutSec 是入站 HTTP 服务器的
	// 读、写、空闲超时（秒）。零值由 app.NewHTTPServer 回落到安全默认值。
	HTTPReadTimeoutSec  int
	HTTPWriteTimeoutSec int
	HTTPIdleTimeoutSec  int
	// RateLimitPerMinute 是每用户每分钟允许的请求数。
	RateLimitPerMinute int
	// TrustedProxies 是「可信反向代理」的 IP / CIDR 白名单，逗号分隔。
	//
	// 只有来自这些地址的请求，其 X-Forwarded-For / X-Real-IP 才会被
	// gin 的 ClientIP() 采信；其余一律按 TCP 直连地址 RemoteAddr 计。
	// 缺省为空 = 不信任任何转发头（安全默认）。
	//
	// 为什么必须显式配置：gin 默认信任 0.0.0.0/0 与 ::/0，于是任何客户端
	// 都能用伪造的 X-Forwarded-For 改写 ClientIP()。未认证限流以 ClientIP()
	// 为 key，登录审计也用它，默认行为等于「限流可被无限绕过 + 审计 IP 可伪造」。
	// 只有确实部署在 Nginx / LB 之后、且该跳会改写 XFF 时才需要填这里，
	// 且必须填代理的**具体**地址段，绝不能填 0.0.0.0/0。
	TrustedProxies string
	// RedisAddr 是票据存储的 Redis 地址（形如 127.0.0.1:6379）。
	// 为空时回落到进程内存实现（仅本地开发；进程重启即丢票，不能上生产）。
	RedisAddr string
	// RedisPassword 是 Redis 密码。
	RedisPassword string
	// RedisDB 是 Redis 逻辑库编号。
	RedisDB int
	// RedisPrefix 是票据键名前缀，便于多环境隔离。
	RedisPrefix string
	// CacheDefaultTTLSec 是缓存正常值的默认存活秒数。
	CacheDefaultTTLSec int
	// CacheJitterRatio 是 TTL 抖动比例（防雪崩），0~1。
	CacheJitterRatio float64
	// CacheNotFoundTTLSec 是「查无此物」空值缓存的存活秒数（防穿透）。
	CacheNotFoundTTLSec int
	// CacheFlushRatePerSec 是降级恢复后回灌内存数据到 Redis 的每秒限速（防打垮）。
	CacheFlushRatePerSec int
	// CacheBreakerThreshold 是 Redis 连续失败多少次后打开熔断（快速失败）。
	CacheBreakerThreshold int
	// CacheBreakerCooldownSec 是熔断冷却秒数，期满转半开探测。
	CacheBreakerCooldownSec int
	// SemesterEndDates 是学期末切换日（MM-DD，逗号分隔，如 "07-10,01-10"）。
	// 稳定类缓存到该日 + userID 哈希偏移后失效。空串时用默认值 07-10,01-10。
	// 解析与偏移逻辑在 jiaowu 包；这里只承载配置字符串。
	SemesterEndDates string
	// DatabaseURL 是 Postgres 连接串（审计流水等结构化数据）。
	// 为空时不启用持久层，审计只写 slog。
	DatabaseURL string

	// 天气小功能（internal/extras/weather）配置。
	// 数据源是中国天气网实况接口，免 key、国内可达；端点可覆盖以便换备源。
	WeatherAPIBase string
	// WeatherRefreshMin 是定时刷新间隔（分钟），<=0 时用默认 60。
	WeatherRefreshMin int
	// WeatherCacheTTLMin 是缓存存活时间（分钟），<=0 时用默认 65。
	WeatherCacheTTLMin int
	// 三校区对应的中国天气网城市 ID，空串时用实测默认值。
	WeatherCityYaan       string
	WeatherCityChengdu    string
	WeatherCityDujiangyan string

	// MinIO 对象存储配置（附件上传）。全部为空时回落到内存实现（仅本地开发）。
	MinIOEndpoint  string
	MinIOAccessKey string
	MinIOSecretKey string
	MinIOBucket    string
	MinIOUseSSL    bool

	// SMTP 发信配置（全部来自环境变量；未配置 SMTP_HOST 时回落到日志实现）。
	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	SMTPFrom     string
	SMTPInsecure bool

	// FCMCredentialsJSON 是 service account JSON 全文（不是路径）。
	// 用环境变量注入而不是挂文件：容器部署下 secret 走 env 是常规做法，
	// 也避免把凭据烤进镜像层。
	FCMCredentialsJSON string
	// FCMProjectID 可留空——service account JSON 里带 project_id 时自动取用。
	FCMProjectID string
	// FCMSendEnabled 是总开关：凭据配了但不想真发时置 false，便于灰度与排障。
	FCMSendEnabled bool
}

// Load 从环境变量装配 Config，并做最小校验。
// 环境变量缺项时回落到默认值，不因缺配置而拒绝启动。
func Load() (Config, error) {
	// 骨架默认（APP_ENV 未显式设置、AUTH_KEY 为空）时允许起一个只有 /healthz 的服务，
	// 兑现 config.go 顶部「无 .env 也能直接 go run」的契约（评审 M2）。
	// 一旦显式声明 APP_ENV 或 prod/staging 强校验生效，就要求显式 ALLOW_INSECURE_DEV。
	allowInsecureDefault := false
	if os.Getenv("APP_ENV") == "" && os.Getenv("AUTH_KEY") == "" {
		allowInsecureDefault = true
	}
	cfg := Config{
		Addr:               envOr("ADDR", ":8080"),
		AppEnv:             envOr("APP_ENV", "dev"),
		LogLevel:           envOr("LOG_LEVEL", "info"),
		ShutdownTimeoutSec: envIntOr("SHUTDOWN_TIMEOUT_SEC", 10),

		OutboundPerUserLimit:     envIntOr("OUTBOUND_PER_USER_LIMIT", 30),
		OutboundPerUserWindowMin: envIntOr("OUTBOUND_PER_USER_WINDOW_MIN", 60),
		OutboundGlobalLimit:      envIntOr("OUTBOUND_GLOBAL_LIMIT", 120),
		OutboundGlobalWindowMin:  envIntOr("OUTBOUND_GLOBAL_WINDOW_MIN", 1),
		// 缺项有安全默认值：占位密钥 + 5 秒超时 + 空白名单。
		TicketKey:               envOr("TICKET_KEY", placeholderTicketKey),
		HTTPTimeoutSec:          envIntOr("HTTP_TIMEOUT_SEC", 5),
		HTTPAllowlist:           envOr("HTTP_ALLOWLIST", ""),
		HTTPAllowPrivateHosts:   envOr("HTTP_ALLOW_PRIVATE_HOSTS", ""),
		HTTPEnforce:             envBoolOr("HTTP_ENFORCE", true),   // 生产默认启用出站闸口
		AccelEnabled:            envBoolOr("ACCEL_ENABLED", false), // 门户免密未验证，默认关闭
		AuthKey:                 envOr("AUTH_KEY", ""),             // 生产强校验要求非空
		AllowInsecureDev:        envBoolOr("ALLOW_INSECURE_DEV", allowInsecureDefault),
		HTTPReadTimeoutSec:      envIntOr("HTTP_READ_TIMEOUT_SEC", 15),
		HTTPWriteTimeoutSec:     envIntOr("HTTP_WRITE_TIMEOUT_SEC", 30),
		HTTPIdleTimeoutSec:      envIntOr("HTTP_IDLE_TIMEOUT_SEC", 90),
		RateLimitPerMinute:      envIntOr("RATE_LIMIT_PER_MINUTE", 60),
		TrustedProxies:          envOr("TRUSTED_PROXIES", ""), // 缺省为空：不信任任何转发头
		RedisAddr:               envOr("REDIS_ADDR", ""),
		RedisPassword:           envOr("REDIS_PASSWORD", ""),
		RedisDB:                 envIntOr("REDIS_DB", 0),
		RedisPrefix:             envOr("REDIS_PREFIX", "nongyu:"),
		CacheDefaultTTLSec:      envIntOr("CACHE_DEFAULT_TTL_SEC", 300),
		CacheJitterRatio:        envFloatOr("CACHE_JITTER_RATIO", 0.2),
		CacheNotFoundTTLSec:     envIntOr("CACHE_NOT_FOUND_TTL_SEC", 15),
		CacheFlushRatePerSec:    envIntOr("CACHE_FLUSH_RATE_PER_SEC", 100),
		CacheBreakerThreshold:   envIntOr("CACHE_BREAKER_THRESHOLD", 5),
		CacheBreakerCooldownSec: envIntOr("CACHE_BREAKER_COOLDOWN_SEC", 5),
		SemesterEndDates:        envOr("SEMESTER_END_DATES", "07-10,01-10"),
		DatabaseURL:             envOr("DATABASE_URL", ""),
		WeatherAPIBase:          envOr("WEATHER_API_BASE", ""),
		WeatherRefreshMin:       envIntOr("WEATHER_REFRESH_MIN", 60),
		WeatherCacheTTLMin:      envIntOr("WEATHER_CACHE_TTL_MIN", 65),
		WeatherCityYaan:         envOr("WEATHER_CITY_YAAN", ""),
		WeatherCityChengdu:      envOr("WEATHER_CITY_CHENGDU", ""),
		WeatherCityDujiangyan:   envOr("WEATHER_CITY_DUJIANGYAN", ""),
		MinIOEndpoint:           envOr("MINIO_ENDPOINT", ""),
		MinIOAccessKey:          envOr("MINIO_ACCESS_KEY", ""),
		MinIOSecretKey:          envOr("MINIO_SECRET_KEY", ""),
		MinIOBucket:             envOr("MINIO_BUCKET", "nongyu"),
		MinIOUseSSL:             envBoolOr("MINIO_USE_SSL", false),

		SMTPHost:     envOr("SMTP_HOST", ""),
		SMTPPort:     envIntOr("SMTP_PORT", 587),
		SMTPUsername: envOr("SMTP_USERNAME", ""),
		SMTPPassword: envOr("SMTP_PASSWORD", ""),

		// 推送（FCM）。三项都为空时推送停留在 NoopSender。
		//
		// FCMCredentialsJSON 存 **service account JSON 全文**而不是文件路径：
		// 容器部署下把凭据挂进镜像/挂载卷都别扭，而 secret 以环境变量注入
		// 是 compose/k8s 的常规做法（见 deploy/README.md 的 Secret 说明）。
		FCMCredentialsJSON: envOr("FCM_CREDENTIALS_JSON", ""),
		// FCMProjectID 可留空：service account JSON 里带 project_id 时自动取。
		FCMProjectID: envOr("FCM_PROJECT_ID", ""),
		// FCMSendEnabled 是总开关：凭据配了但不想真发时置 false，便于灰度。
		FCMSendEnabled: envBoolOr("FCM_SEND_ENABLED", false),
		SMTPFrom:       envOr("SMTP_FROM", ""),
		SMTPInsecure:   envBoolOr("SMTP_INSECURE", false),
	}

	if cfg.ShutdownTimeoutSec <= 0 {
		return Config{}, fmt.Errorf("SHUTDOWN_TIMEOUT_SEC 必须为正整数，当前值：%d", cfg.ShutdownTimeoutSec)
	}
	if cfg.HTTPTimeoutSec <= 0 {
		return Config{}, fmt.Errorf("HTTP_TIMEOUT_SEC 必须为正整数，当前值：%d", cfg.HTTPTimeoutSec)
	}

	signingKeys, err := ParseAppSigningKeys(os.Getenv("APP_SIGNING_KEYS"))
	if err != nil {
		return Config{}, fmt.Errorf("APP_SIGNING_KEYS 无法解析：%w", err)
	}
	cfg.AppSigningKeys = signingKeys

	// 可信代理白名单：空是安全默认；格式错误一律拒绝启动，
	// 避免「配了但静默没生效」把限流暴露在伪造 XFF 之下。
	if _, err := ParseTrustedProxies(cfg.TrustedProxies); err != nil {
		return Config{}, err
	}

	// 生产强校验：ADR-0001 的安全不变量不得被默认值或环境变量悄悄弱化。
	//
	// 判据用 IsProductionLike（覆盖 prod / production / staging）而不是
	// isProduction（只认 prod / production）：staging 是准生产，若跳过这里的
	// 校验，就会用开发占位 TICKET_KEY 起服务，tgt / 身份证号密文可被源码里
	// 公开的默认密钥直接解开（见 platform/cipher.go 的弱密钥修复）。
	// IsProductionLike 已是 app.New 判「必须挂认证」的同一口径，两处保持一致。
	if IsProductionLike(cfg.AppEnv) {
		if cfg.TicketKey == placeholderTicketKey || strings.TrimSpace(cfg.TicketKey) == "" {
			return Config{}, fmt.Errorf("prod 环境必须显式配置 TICKET_KEY，不得使用开发占位密钥")
		}
		if len(cfg.TicketKey) < minProductionTicketKeyLen {
			return Config{}, fmt.Errorf("prod 环境 TICKET_KEY 至少 %d 字节，当前 %d", minProductionTicketKeyLen, len(cfg.TicketKey))
		}
		if !cfg.HTTPEnforce {
			return Config{}, fmt.Errorf("prod 环境不得关闭 HTTP_ENFORCE（出站闸口强制）")
		}
		if strings.TrimSpace(cfg.AuthKey) == "" {
			return Config{}, fmt.Errorf("prod 环境必须显式配置 AUTH_KEY（认证令牌签名密钥）")
		}
		// 光「非空」不够：HMAC 密钥太短可被穷举，等于任意人都能伪造会话令牌。
		// 与 TICKET_KEY / APP_SIGNING_KEYS 同一口径，生产强制最小长度。
		if len(cfg.AuthKey) < minProductionAuthKeyLen {
			return Config{}, fmt.Errorf("prod 环境 AUTH_KEY 至少 %d 字节，当前 %d（短密钥可被穷举伪造令牌）",
				minProductionAuthKeyLen, len(cfg.AuthKey))
		}
		if cfg.RateLimitPerMinute <= 0 {
			return Config{}, fmt.Errorf("prod 环境 RATE_LIMIT_PER_MINUTE 必须为正整数")
		}
		if strings.TrimSpace(cfg.RedisAddr) == "" {
			return Config{}, fmt.Errorf("prod 环境必须配置 REDIS_ADDR（票据需外置持久，内存实现重启即丢）")
		}
		if len(cfg.AppSigningKeys) == 0 {
			return Config{}, fmt.Errorf("prod 环境必须显式配置 APP_SIGNING_KEYS（Android 请求签名密钥，格式 kid:base64url）")
		}
	}
	return cfg, nil
}

// ParseAppSigningKeys 解析 APP_SIGNING_KEYS。
// 格式：kid:base64url[,kid2:base64url]。base64url 无 padding，解码后至少 32 字节。
// 空串返回 nil, nil。格式错误无论环境都拒绝，避免悄悄用错密钥。
func ParseAppSigningKeys(raw string) (map[string][]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string][]byte)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, b64, ok := strings.Cut(part, ":")
		if !ok || !validAppSigningKeyID(id) {
			return nil, fmt.Errorf("条目 %q 必须是 kid:base64url", part)
		}
		key, err := base64.RawURLEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("kid %s 的密钥不是无 padding 的 base64url：%w", id, err)
		}
		if len(key) < 32 {
			return nil, fmt.Errorf("kid %s 的密钥至少 32 字节，当前 %d", id, len(key))
		}
		if _, exists := out[id]; exists {
			return nil, fmt.Errorf("kid %s 重复", id)
		}
		out[id] = key
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有解析出任何密钥")
	}
	return out, nil
}

// ParseTrustedProxies 解析可信反向代理白名单（逗号分隔的 IP 或 CIDR）。
//
// 空串返回 nil：调用方据此把 gin 配成「不信任任何转发头」（安全默认）。
// 每条必须是合法 IP 或 CIDR；显式拒绝 0.0.0.0/0 与 ::/0 —— 那等价于
// 信任全网，正是伪造 X-Forwarded-For 绕限流的根因，不允许通过配置复活。
func ParseTrustedProxies(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		// 凭空补全 /32 /128 不是必须的：gin 自己会补。这里只做合法性校验。
		if strings.Contains(p, "/") {
			ip, _, err := net.ParseCIDR(p)
			if err != nil {
				return nil, fmt.Errorf("TRUSTED_PROXIES 条目 %q 不是合法 CIDR：%w", p, err)
			}
			if ip.IsUnspecified() {
				return nil, fmt.Errorf("TRUSTED_PROXIES 不得包含全网段 %q（会重新开放 XFF 伪造）", p)
			}
		} else {
			ip := net.ParseIP(p)
			if ip == nil {
				return nil, fmt.Errorf("TRUSTED_PROXIES 条目 %q 不是合法 IP", p)
			}
			if ip.IsUnspecified() {
				return nil, fmt.Errorf("TRUSTED_PROXIES 不得包含非指定地址 %q", p)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func validAppSigningKeyID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// IsProductionLike 判断是否为「必须开启认证」的真实部署环境。
//
// 覆盖 prod / production / staging：staging 是准生产，AUTH_KEY 为空时若放行，
// 会静默以「所有业务端点无身份校验」启动（评审 M1）。
// dev 与 test 不在其中：dev 有 AllowInsecureDev 显式开关兜底，test 是单测上下文。
func IsProductionLike(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "prod", "production", "staging":
		return true
	}
	return false
}

// envOr 读取字符串环境变量，缺失或为空时返回默认值。
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envIntOr 读取整数环境变量，缺失或非法时返回默认值。
func envIntOr(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// envFloatOr 读取浮点环境变量，缺失或非法时返回默认值。
func envFloatOr(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// envBoolOr 读取布尔环境变量（true/1/yes/on 为真），缺失或非法时返回默认值。
func envBoolOr(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}
