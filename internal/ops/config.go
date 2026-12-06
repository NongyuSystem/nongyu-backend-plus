package ops

// 配置的**只读查看**端点。
//
// ## 为什么只做只读
//
// 本仓的配置全部来自环境变量（config.Load()），进程启动时一次性读入并
// 分发到各子域（Cipher、HTTPDoer、限流器等）。改环境变量**必须重启进程**才生效，
// 所以「在线修改配置」这件事在这里没有意义：写了也不会生效，
// 反而会造出「管理台说改好了、实际还是旧值」这类最难排查的故障。
//
// 因此本端点只回答「现在到底是什么配置」，用于排障与核对部署。
// 真要改配置，走：改 .env → 重启容器（docker compose up -d --force-recreate server）。
//
// ## 脱敏
//
// 所有密钥类字段一律只回**是否已配置**与**长度**，绝不回值。
// 这是硬约束：管理台会话泄露不应等于凭据泄露。

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// ConfigView 是配置的对外形状（已脱敏）。
//
// 字段选择原则：只放「排障时需要知道、且泄露了也无害」的。
// 凡是能直接用来伪造身份、解密票据、访问存储的，一律不给值。
type ConfigView struct {
	AppEnv string `json:"appEnv"`
	// Addr 是监听地址（容器内）。
	Addr string `json:"addr"`

	// ── 安全相关：只报「是否启用」 ────────────────────────────────
	AuthEnabled    bool `json:"authEnabled"`
	AppSignEnabled bool `json:"appSignEnabled"`
	TicketKeySet   bool `json:"ticketKeySet"`
	// TicketKeyLen 只报长度，用于核对「换过密钥但长度一样」这种部署错位。
	TicketKeyLen int `json:"ticketKeyLen"`

	// ── 出站 ──────────────────────────────────────────────────
	HTTPEnforce    bool   `json:"httpEnforce"`
	OutboundDoer   string `json:"outboundDoer"`
	HTTPAllowlist  string `json:"httpAllowlist"`
	HTTPTimeoutSec int    `json:"httpTimeoutSec"`
	AccelEnabled   bool   `json:"accelEnabled"`

	// ── 存储：只报「配没配」与实现类型 ──────────────────────────
	DatabaseConfigured bool   `json:"databaseConfigured"`
	RedisConfigured    bool   `json:"redisConfigured"`
	RedisAddr          string `json:"redisAddr"` // 地址本身不是密钥
	RedisDBNum         int    `json:"redisDb"`
	MinIOConfigured    bool   `json:"minioConfigured"`
	MinIOEndpoint      string `json:"minioEndpoint"`
	MinIOBucket        string `json:"minioBucket"`
	StoreMode          string `json:"storeMode"` // postgres / memory
	SMTPSet            bool   `json:"smtpSet"`

	// ── 限流与超时 ─────────────────────────────────────────────
	RateLimitPerMinute int `json:"rateLimitPerMinute"`
	ShutdownTimeoutSec int `json:"shutdownTimeoutSec"`
	TrustedProxyCount  int `json:"trustedProxyCount"`

	// ── 可热改项的说明 ──────────────────────────────────────────
	//
	// 明确告诉调用方「这里看到的值，改了要不要重启」。
	// 目前**没有任何一项可热改**，所以整个配置都要求重启；
	// 保留这个字段是为了将来真有热改项时不必改契约。
	RequiresRestart []string `json:"requiresRestart"`
}

// ConfigSource 是配置视图的来源（由装配层注入，避免 ops 直接 import config
// 造成「运维域依赖全仓配置结构」这种强耦合）。
type ConfigSource func() ConfigView

// RegisterConfig 挂载配置查看端点。
//
//	GET /admin/ops/config   当前生效配置（已脱敏）
func RegisterConfig(r gin.IRouter, src ConfigSource) {
	r.GET(BasePath+"/config", func(c *gin.Context) {
		if src == nil {
			c.JSON(http.StatusOK, gin.H{"configured": false})
			return
		}
		v := src()
		// 所有配置项都靠环境变量，改任一项都要重启——如实写进响应，
		// 免得运维在管理台翻了半天才发现「改了不生效」。
		v.RequiresRestart = []string{
			"env（全部项）：本仓配置来自环境变量，进程启动时读入，修改后需重启容器",
		}
		c.JSON(http.StatusOK, v)
	})
}
