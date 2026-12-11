package jiaowu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

// RegisterCache 挂载回传缓存子域的三条路由（#40/#34）。
//
//	GET    /school/jiaowu/cache/:dataType   命中直返；未命中回 200 + code=cache_miss
//	POST   /school/jiaowu/cache/:dataType   回传解析后的 JSON（schema 校验后写入）
//	DELETE /school/jiaowu/cache/:dataType   缓存失效（60 秒间隔）
//
// 与 #37 的结论一致：**不为 14 个功能各建语义端点**。前端要取教务页面时用已有的
// GET /school/address?path=<教务路径> 自己拼——语义端点的信息量与它等价。
//
// 2026-11-17 前缀分层：原为 /school/cache/*，改为 /school/jiaowu/cache/*。
// 理由是 /school/ 下将同时存在 jiaowu 与 secondclass 两个学校侧系统，
// 顶层的 /school/cache 说不出「是谁的缓存」；加 /jiaowu/ 段后归属自明。
// 二课侧对应 /school/secondclass/cache/*，两边形状同构、前缀不同。
func RegisterCache(r gin.IRouter, svc *Service) {
	r.GET("/school/jiaowu/cache/:dataType", cacheGetHandler(svc))
	r.POST("/school/jiaowu/cache/:dataType", cacheSubmitHandler(svc))
	r.DELETE("/school/jiaowu/cache/:dataType", cacheInvalidateHandler(svc))
}

// cacheEnvelope 是成功响应的信封（#40 + #41 Q4 + #32 Q4 三层叠加后的最终形状）。
//
// Payload 用 json.RawMessage 原样透出：缓存里存的就是前端回传的那段 JSON，
// 而且它可能是数组、对象或 null（15 类里三种形状都有），
// 用 map 接会丢掉数组形态，再解一次再编回去也只是白白改变字段顺序。
type cacheEnvelope struct {
	Payload       json.RawMessage `json:"payload"`
	Success       *bool           `json:"success,omitempty"`
	SchemaVersion int             `json:"schemaVersion"`
	FetchedAt     string          `json:"fetchedAt"`
	Stale         bool            `json:"stale"`
}

// cacheMissResponse 是未命中的响应：HTTP 200 + 业务码 cache_miss。
//
// 客户端是纯执行器：拿 address + cookies 交给后端代取链路（或直接请求），
// 自己解析 HTML、把 JSON 回传。两种形态**同构**——区别只在地址与 cookie 的内容。
//
// address 形态取决于请求头 X-Nongyu-Campus-Network：
//   - 校内（direct）：直连教务 URL，cookies 装 ASPSESSIONID（后端用 tgt 换）；
//   - 校外（vpn）：WebVPN 编码地址，cookies 装 wengine_vpn_ticket（后端保管库取）。
//
// 客户端什么都没有、全在后端取（2026-11-18 拍板）：两种形态都必须把配给该地址的
// cookie 放进 cookies，否则代取链路拿不到凭据。取不到票时 cookies 为空、
// session=unavailable；弹窗由客户端自己判 302，后端不造零出站看不出的状态字段。
type cacheMissResponse struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Target  string         `json:"target,omitempty"`
	Address string         `json:"address,omitempty"`
	Method  string         `json:"method,omitempty"`
	Cookies []IssuedCookie `json:"cookies"`
	Parser  string         `json:"parser,omitempty"`
	// Needs / BasePath：缺入参的类型（教室、教师）没有完整地址，
	// 但必须告诉客户端缺什么、骨架路径长什么样，否则它拿到空 address 无从下手。
	Needs string `json:"needs,omitempty"`
	// BasePath 是缺入参时可用的骨架路径（不含 query），客户端自己拼。
	BasePath string `json:"basePath,omitempty"`
	// Mode 是本次判定出的地址形态：direct（直连）或 vpn（经网关编码）。
	Mode string `json:"mode,omitempty"`
	// Session 是会话语义：ok（已下发票）/ unavailable（需要票但没拿到）。
	Session string `json:"session,omitempty"`
}

// sessionStateUnavailable 表示需要票但没拿到（未接 issuer、无 tgt、无网关票）。
const sessionStateUnavailable = "unavailable"

// dataTypeFromPath 从 URL 取并校验 dataType。
//
// 只认受控词表里的 15 个名字（#41）。未知名直接 400，绝不把用户输入当缓存键的一段拼进去。
func dataTypeFromPath(c *gin.Context) (DataType, bool) {
	dt, ok := ParseDataType(c.Param("dataType"))
	if !ok {
		c.JSON(http.StatusBadRequest, errorResponse{
			Code:    "target_denied",
			Message: "不支持的 dataType",
		})
		return "", false
	}
	return dt, true
}

// requireUserID 取认证上下文里的 userID。
// 身份只来自中间件写入的上下文，永不读请求体或 query 里的 userID（#40）。
func requireUserID(c *gin.Context) (string, bool) {
	userID := c.GetString(school.CtxUserID)
	if userID == "" {
		c.JSON(http.StatusUnauthorized, errorResponse{Code: "unauthorized", Message: "缺少已认证身份"})
		return "", false
	}
	return userID, true
}

// cacheGetHandler 处理命中直返。
//
// fallback=1 表示「客户端刚才直连教务失败了，请把旧数据给我」——只有这种调用会返回
// stale=true（#32 把 stale 的触发方限定为客户端上报失败）。
func cacheGetHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		dt, ok := dataTypeFromPath(c)
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		fallback := c.Query("fallback") == "1"
		snap, err := svc.CacheGet(c.Request.Context(), userID, dt, fallback)
		if err != nil {
			if errors.Is(err, ErrCacheMiss) {
				c.JSON(http.StatusOK, svc.cacheMiss(c.Request.Context(), userID, dt,
					c.GetHeader(HeaderCampusNetwork)))
				return
			}
			writeCacheError(c, err)
			return
		}
		c.JSON(http.StatusOK, envelopeOf(snap))
	}
}

// cacheSubmitHandler 接收前端回传的 JSON。
//
// 体上限 1 MiB（#40）：用 MaxBytesReader 在读取层就截断，不先读进内存再判长度。
func cacheSubmitHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		dt, ok := dataTypeFromPath(c)
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSubmitBytes)
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			// MaxBytesReader 超限会在这里报错。
			c.JSON(http.StatusRequestEntityTooLarge, errorResponse{
				Code:    "payload_too_large",
				Message: "回传体超过 1 MiB",
			})
			return
		}

		snap, err := svc.CacheSubmit(c.Request.Context(), userID, dt, body)
		if err != nil {
			writeCacheError(c, err)
			return
		}
		c.JSON(http.StatusOK, envelopeOf(snap))
	}
}

// cacheInvalidateHandler 让本用户该类型的缓存失效（#34）。
func cacheInvalidateHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		dt, ok := dataTypeFromPath(c)
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		if err := svc.CacheInvalidate(c.Request.Context(), userID, dt); err != nil {
			writeCacheError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"invalidated": true})
	}
}

// writeCacheError 把缓存子域的错误映射成 HTTP 响应。
//
// 状态码依据 #39 的两张表：schema_rejected 是调用方数据问题（400）、
// 刷新过频是限流（429）、缓存层未配置是服务不可用（503）。
func writeCacheError(c *gin.Context, err error) {
	var rejected *SchemaRejectedError
	switch {
	case errors.As(err, &rejected):
		// 只回统一文案：具体哪个字段不符合属内部细节，进日志不进响应（#39 Q4）。
		c.JSON(http.StatusBadRequest, errorResponse{
			Code:    "schema_rejected",
			Message: "回传体形状校验未通过",
		})
	case errors.Is(err, ErrRefreshTooSoon):
		c.Header("Retry-After", strconv.Itoa(RefreshRetryAfter()))
		c.JSON(http.StatusTooManyRequests, errorResponse{
			Code:    "refresh_too_soon",
			Message: "刷新过于频繁，请稍后再试",
		})
	case errors.Is(err, ErrPublicCacheAdminOnly):
		c.JSON(http.StatusForbidden, errorResponse{
			Code:    "public_cache_admin_only",
			Message: "公共服务缓存仅管理员可失效",
		})
	case errors.Is(err, ErrCacheUnavailable):
		c.JSON(http.StatusServiceUnavailable, errorResponse{
			Code:    "cache_unavailable",
			Message: "缓存服务未启用",
		})
	default:
		c.JSON(http.StatusInternalServerError, errorResponse{
			Code:    "internal_error",
			Message: "内部错误",
		})
	}
}

// cacheMiss 组装未命中 recipe。
//
// 地址形态由请求头 X-Nongyu-Campus-Network 决定（见 accessModeOf）：
//
//	direct → 直连教务地址 + ASPSESSIONID（后端用已保管 tgt 换；要求后端能到 jiaowu）
//	vpn    → WebVPN 编码地址，**下发网关票**，分公共/私有两套凭据（见下）
//
// vpn 形态**会下发 wengine_vpn_ticket**（2026-11-17 的 206cbf1 起，本条注释曾长期
// 停留在更早的「不下发票」版本，与实现相反，2026-12-07 更正）。票的来源按数据类型分：
//
//   - 公共类（IsPublicDataType）：取数账号池里管理员的网关票，见 publicCacheMiss。
//     所有学生共享同一份账号与同一份全局缓存，不碰学生自己的凭据。
//   - 私有类：该学生自己交给后端的网关票，见 webvpnCookiesForClient。
//
// 两套都必须在**下发前**用换到的 st 回投编码 caslogin 建立网关侧教务会话：
// 网关上的「已登录教务」状态绑在票上但会被公开页重置，只在交票时预热一次不够，
// 故每次 miss 都重跑一次幂等的 CAS 三跳（见 webvpnCookiesForClient 的说明）。
//
// 换票失败时**仍回 200**，只是 cookies 为空、session=unavailable。
// 不把 issuer 的错误文本写进响应或日志：那里可能带凭据前缀。
func (s *Service) cacheMiss(ctx context.Context, userID string, dt DataType, declared string) cacheMissResponse {
	mode := accessModeOf(declared)
	recipe := recipeOf(dt, mode)
	resp := cacheMissResponse{
		Code:     "cache_miss",
		Message:  "没有可用缓存",
		Target:   string(school.TargetJiaowu),
		Address:  recipe.Address,
		Method:   http.MethodGet,
		Cookies:  []IssuedCookie{},
		Parser:   recipe.Parser,
		Needs:    recipe.Needs,
		BasePath: recipe.BasePath,
		Mode:     string(mode),
		Session:  sessionStateUnavailable,
	}

	if mode == AccessVPN {
		// 公共类（全站共有页）：用管理员维护的取数账号池，不碰学生自己的凭据。
		// 这样所有学生命中同一份全局缓存，也不会出现「公开页重置了某个学生
		// 的教务会话」这类按人分叉的问题。
		if IsPublicDataType(dt) {
			return s.publicCacheMiss(ctx, resp, dt)
		}

		// 私有类：下发学生自己的网关票，并每次重新预热网关侧教务会话。
		// 客户端是纯执行器（拿票直连、不做 CAS），不预热会拿到 1841 字节登录页。
		//
		// 顺序要紧：**先确认有票，再消耗出站配额**。
		// 反过来的话，没交过票的请求（根本没换票、零出站）也会吃掉配额，
		// 让真正需要换票的用户被提前限流——这是实测出来的坑。
		ticketCookies, hasTicket := s.webvpnTicketOnly(ctx, userID)
		if !hasTicket {
			s.audit(ctx, userID, "cache_miss", "vpn_ticket_missing", string(school.TargetWebvpn))
			return resp // session=unavailable, cookies=[]
		}

		// 有票才出站，出站必须过限流。
		// 被限时不发 CAS 请求，但仍把票给客户端——它自己直连只需网关票，
		// 不需要后端预热（会拿到登录壳，由客户端自己重新登录）。
		if !s.allowOutbound(ctx, userID, "cache_miss") {
			resp.Cookies = ticketCookies
			return resp
		}
		cookies, casOK := s.webvpnCookiesForClient(ctx, userID)
		if len(cookies) == 0 {
			s.audit(ctx, userID, "cache_miss", "vpn_ticket_missing", string(school.TargetWebvpn))
			return resp // session=unavailable, cookies=[]
		}
		resp.Cookies = cookies
		if !casOK {
			// 票在但会话没建上：地址与票仍给出，session 标 unavailable。
			return resp
		}
		resp.Session = "ok"
		s.audit(ctx, userID, "cache_miss", "vpn_ticket_ready", string(school.TargetWebvpn))
		return resp
	}

	// 校内形态：拿教务会话票。
	if s.sessions == nil {
		s.audit(ctx, userID, "cache_miss", "session_unavailable", string(school.TargetJiaowu))
		return resp
	}
	// IssueSession 会用保管的 tgt 走一次教务登录，是出站行为，同样要限流。
	// 被限时不换票：只下发地址，客户端可自行用校内网络直接访问教务。
	if !s.allowOutbound(ctx, userID, "cache_miss") {
		return resp
	}
	cookies, err := s.sessions.IssueSession(ctx, userID)
	if err != nil || len(cookies) == 0 {
		// 换票失败（常见原因：没保管 tgt）时把配额退回去——
		// 这次实际上没有对教务造成任何负载，不该占用用户的额度。
		s.refundOutbound(userID)
		s.audit(ctx, userID, "cache_miss", "session_unavailable", string(school.TargetJiaowu))
		return resp
	}
	resp.Cookies = cookies
	resp.Session = "ok"
	s.audit(ctx, userID, "cache_miss", "session_ok", string(school.TargetJiaowu))
	return resp
}

// publicFetchAccountKey 是公共类出站限流用的固定 key。
//
// 不用学号的原因：公共类走全站共享的取数账号，学校侧观察到的是那一个账号。
// 一百个学生查同一页，被看到的仍是「一个账号打了一百次」，
// 按学号分别计数等于没有限额。用固定串让所有公共类出站共享同一个配额。
const publicFetchAccountKey = "__public_fetch_account__"

// publicCacheMiss 处理公共类（全站共有页）的未命中：凭据全部来自取数账号池，
// 不碰请求学生的 tgt/网关票，因此所有学生拿到的是同一份凭据、写同一份全局缓存。
//
// 池不可用时返回带专用 code 的响应，绝不静默回退到学生自己的凭据——那会让
// 公共数据按人分叉，也违反「公共服务使用管理员账号」的约定。
func (s *Service) publicCacheMiss(ctx context.Context, resp cacheMissResponse, dt DataType) cacheMissResponse {
	// 缺入参的查询类（教室/教师等）：只给 needs + basePath，让客户端自己拼，
	// 不碰取数账号池——它没有完整地址可取，也不该消耗池账号。
	if resp.Needs != "" {
		s.audit(ctx, "", "cache_miss_public", "needs_input", string(dt))
		return resp
	}
	if s.fetchAccounts == nil || s.fetchST == nil {
		resp.Code = "fetch_account_unavailable"
		resp.Message = "公共服务取数账号未配置，请联系管理员"
		s.audit(ctx, "", "cache_miss_public", "no_pool", string(dt))
		return resp
	}
	acct, err := s.fetchAccounts.Pick(ctx)
	if err != nil {
		resp.Code = "fetch_account_unavailable"
		resp.Message = "没有可用的公共服务取数账号，请联系管理员"
		s.audit(ctx, "", "cache_miss_public", "no_account", string(dt))
		return resp
	}
	// 公共类同样会出站（换 st + CAS 三跳），必须限流。
	//
	// key 用固定串而不是学号：这是**全站共享的取数账号**，
	// 学校侧看到的是那一个管理员账号的行为，按学号限流毫无意义——
	// 一百个学生查同一页，被观察到的仍然是一个账号打了一百次。
	// 所以公共类只受全局限额约束（key 传固定串 → 单学号维度独立计数）。
	if !s.allowOutbound(ctx, publicFetchAccountKey, "cache_miss_public") {
		resp.Code = "fetch_throttled"
		resp.Message = "公共服务请求过于频繁，请稍后再试"
		return resp
	}
	// 用池账号的整套 auth cookie 换 st，再用池账号的网关票建网关侧教务会话。
	st, err := s.fetchST.IssueSTWithCredential(ctx, acct.CookieHeader)
	if err != nil {
		// 换票失败说明没真正打到教务，退还配额。
		s.refundOutbound(publicFetchAccountKey)
		_ = s.fetchAccounts.MarkFailure(ctx, acct.ID)
		resp.Code = "fetch_account_st_failed"
		resp.Message = "公共服务取数账号换票失败，请联系管理员"
		s.audit(ctx, "", "cache_miss_public", "st_failed", string(dt))
		return resp
	}
	if err := s.runCASRedirects(ctx, "", acct.VPNTicket, st); err != nil {
		_ = s.fetchAccounts.MarkFailure(ctx, acct.ID)
		resp.Code = "fetch_account_cas_failed"
		resp.Message = "公共服务取数账号建会话失败，请联系管理员"
		s.audit(ctx, "", "cache_miss_public", "cas_failed", string(dt))
		return resp
	}
	// **刻意不下发 acct.VPNTicket**。
	//
	// VPNTicket 是取数账号的 `wengine_vpn_ticket`——相当于该管理员的
	// WebVPN 长期身份凭据（不是一次性票据）。把它放进任意学生都能拿到的
	// 响应里，等于把管理员在校方系统的身份发出去：拿到后可以长期、
	// 脱离本系统冒充该账号访问所有经网关代理的校内系统。
	//
	// 那客户端怎么取数？公共类本来就是**服务端代取**：这里已经把会话建好了
	// （runCASRedirects 成功），后续由服务端自己抓页面并写全局缓存，
	// 客户端不需要、也不该拿着网关票去直连。session=ok 表示「服务端已就绪」。
	//
	// 曾经这里下发 acct.VPNTicket，属越权泄露，已修。
	resp.Cookies = []IssuedCookie{}
	resp.Session = "ok"
	s.audit(ctx, "", "cache_miss_public", "ok", string(dt))
	return resp
}

// envelopeOf 把缓存快照翻成对外信封。
func envelopeOf(snap CacheSnapshot) cacheEnvelope {
	return cacheEnvelope{
		Payload:       snap.Payload,
		Success:       snap.Success,
		SchemaVersion: snap.SchemaVersion,
		FetchedAt:     snap.FetchedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		Stale:         snap.Stale,
	}
}
