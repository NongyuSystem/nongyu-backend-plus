package app

// 本文件装配 **业务域路由**：教务 → 校内状态/校外访问 → 二课 → 身份路由
// → 内容（公告/帖子/皮肤/埋点）→ 消息 → 管理端 → 观测出口。
//
// 每个域都遵循同一个三段式：
//
//	构造 Service（注入 Repo / Clock / 可选依赖）
//	→ 注入可选能力（BindXxx，缺依赖时不 bind、端点不挂）
//	→ 注册路由（RegisterXxx）
//
// 「缺依赖」一律走**告警 + 不挂路由**，绝不让进程起不来——其它域不该被一个可选依赖拖死。
// 唯一的例外是 schema 校验失败时宁可不挂端点：挂上去也只会写入未校验的数据。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"nongyu-backend-plus/internal/app/bridge"
	"nongyu-backend-plus/internal/app/httpserver"
	jiaowustore "nongyu-backend-plus/internal/school/jiaowu/store"
	"strconv"
	"strings"
	"time"

	"nongyu-backend-plus/internal/app/notify"
	"nongyu-backend-plus/internal/app/purger"
	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/content/feed"
	feedstore "nongyu-backend-plus/internal/content/feed/store"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/content/post/store"
	"nongyu-backend-plus/internal/extras/about"
	"nongyu-backend-plus/internal/extras/publish"
	"nongyu-backend-plus/internal/extras/release"
	"nongyu-backend-plus/internal/extras/track"
	"nongyu-backend-plus/internal/extras/weather"
	identityflow "nongyu-backend-plus/internal/identity/flow"
	identityuser "nongyu-backend-plus/internal/identity/user"
	"nongyu-backend-plus/internal/message"
	"nongyu-backend-plus/internal/metaverse"
	"nongyu-backend-plus/internal/ops"
	"nongyu-backend-plus/internal/ops/dockerops"
	"nongyu-backend-plus/internal/ops/rtconfig"
	rtstore "nongyu-backend-plus/internal/ops/rtconfig/store"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/platform/biztime"
	"nongyu-backend-plus/internal/platform/mail"
	"nongyu-backend-plus/internal/school/jiaowu"
	"nongyu-backend-plus/internal/school/presence"
	"nongyu-backend-plus/internal/school/schoolauth"
	"nongyu-backend-plus/internal/school/secondclass"
	scstore "nongyu-backend-plus/internal/school/secondclass/store"
	"nongyu-backend-plus/internal/school/sites"
	"nongyu-backend-plus/internal/school/tasks"
	"nongyu-backend-plus/internal/school/xsgz"
	"nongyu-backend-plus/internal/server"
	"nongyu-backend-plus/internal/skin"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"nongyu-backend-plus/internal/extras/apikey"
	"nongyu-backend-plus/internal/extras/classroom"
	"nongyu-backend-plus/internal/extras/guides"
)

// domainDeps 是装配第四阶段的产物：需要挂到 App 上的运行时句柄。
type domainDeps struct {
	cancelRenew context.CancelFunc
	renewDone   <-chan struct{}
	flushDone   <-chan struct{}
	// persistPurgeDone 是缓存持久层清理循环的结束信号（未启用持久层时为 nil）。
	persistPurgeDone   <-chan struct{}
	cancelPersistPurge context.CancelFunc
	notifier           *notify.Notifier
	trackSvc           *track.Service
	weatherDone        <-chan struct{}
	chatHub            *chat.Hub
	chatHubCancel      context.CancelFunc
	chatHubDone        <-chan struct{}
	closeChatBus       func() error
	// chatSvc 是聊天域服务，由 assembleSocial 构造后挂出来，
	// 让管理端路由段（adminGroup 在本函数后面才建）能注册 chat.RegisterAdmin。
	// 只在 cfg.AuthKey 非空时非 nil。
	chatSvc             *chat.Service
	metaverseSvc        *metaverse.Service
	metaverseCanVisit   func(ctx context.Context, viewerID, ownerID int64) (bool, error)
	cancelRankRecompute context.CancelFunc
	rankRecomputeDone   <-chan struct{}
}

// buildDomains 构造并注册全部业务域路由。
// clientAppID 是客户端（农屿 App）的 applicationId。
//
// 发布域「发布成功」时只对客户端本体同步版本历史：将来若有其它应用
// （别的包名）复用同一套发布域，它们不应污染农屿自己的历史页。
// 与客户端 app/build.gradle.kts 的 applicationId 一致（com.nongyu.appplus）。
const clientAppID = "com.nongyu.appplus"

func buildDomains(cfg config.Config, infra infraDeps, httpStack *httpStack, id identityDeps, repos repoBundle, pgPool *pgxpool.Pool, logger *slog.Logger, auditStore mail.AuditStore, pgAudit *mail.PGAuditStore) (domainDeps, error) {
	var d domainDeps
	engine := httpStack.engine
	clock := infra.clock

	// ── 教务域 ────────────────────────────────────────────────────
	//
	// 编排：把 platform 能力通过接口注入教务子域，再把子域路由注册到 gin.Engine。
	// 业务子域不 import app/server/config；装配是这一层唯一职责（架构落点草图 §8）。
	// #17 起用 NewWithAccel + RegisterAccel：加速开关从 cfg.AccelEnabled 读（默认 false），
	// 端点在生产装配里真正可达；续期调度器把观测周期回喂给 Service 的写票 TTL。
	scheduler := jiaowu.NewRenewScheduler(infra.tickets, clock)
	jiaowuSvc := jiaowu.NewWithAccel(infra.doer, infra.tickets, infra.cipher, clock, logger, cfg.AccelEnabled)
	jiaowuSvc.BindRenewScheduler(scheduler)
	jiaowuSvc.BindAuditStore(auditStore)
	// 出站限流：防止后端主动打教务（换票 / CAS 三跳）的频率被学校侧
	// 观察成异常行为。这是**不可逆风险**的防线——被封之后没有补救手段，
	// 所以宁可保守。缓存只能挡重复请求，挡不住「查很多不同数据」。
	jiaowuSvc.BindOutboundLimiter(jiaowu.NewOutboundLimiter(jiaowu.LimiterOptions{
		Clock:         clock,
		PerUserLimit:  cfg.OutboundPerUserLimit,
		PerUserWindow: time.Duration(cfg.OutboundPerUserWindowMin) * time.Minute,
		GlobalLimit:   cfg.OutboundGlobalLimit,
		GlobalWindow:  time.Duration(cfg.OutboundGlobalWindowMin) * time.Minute,
	}))
	logger.Info("教务出站限流已启用",
		"per_user", fmt.Sprintf("%d 次 / %d 分钟", cfg.OutboundPerUserLimit, cfg.OutboundPerUserWindowMin),
		"global", fmt.Sprintf("%d 次 / %d 分钟", cfg.OutboundGlobalLimit, cfg.OutboundGlobalWindowMin))

	// 缓存持久层（L2）：配了数据库才启用。
	//
	// 作用：Redis 丢数据时数据还在库里，学生不必重新去教务取，
	// 后端也不必再换票（那既是学校侧可见的异常行为，也是用户可感知的等待）。
	// 没配 DATABASE_URL 时退化为只有 Redis，行为与改动前完全一致。
	if p := jiaowustore.NewPersist(infra.pgPool); p != nil {
		jiaowuSvc.BindPersistStore(p)
		logger.Info("教务缓存持久层已启用（Redis 丢失可恢复）")
		// 定期清理过期行。用 ticker 而不是引 cron 依赖：
		// 本仓已有同样模式（审计 flush），不值得为一个定时器加库。
		// 用自己的 ctx（而不是后面定时循环那个 renewCtx）：清理与续期
		// 是两件互不相干的事，共用一个 ctx 会让关停顺序变得难以推理。
		purgeCtx, cancelPurge := context.WithCancel(context.Background())
		d.cancelPersistPurge = cancelPurge
		d.persistPurgeDone = purger.Run(purgeCtx, time.Hour, 1000, 20, logger, p.PurgeExpired)
	}
	// 稳定类（课表/成绩等）缓存到学期末才失效；日期由管理员配置，按用户哈希偏移防雪崩。
	jiaowuSvc.BindSemesterEndDates(cfg.SemesterEndDates)

	// 公共类取数账号池：只有 tgt + webvpn 票、不对应任何 app 用户的专用凭据，
	// 由管理员通过管理端维护。配了 DATABASE_URL 走 PG（加密落库），否则走内存。
	var fetchAccountAdmin jiaowu.FetchAccountAdminStore
	if pgPool != nil {
		repo := jiaowustore.NewFetchAccountPGRepo(pgPool, cfg.TicketKey, clock.Now)
		jiaowuSvc.BindFetchAccountPool(repo)
		fetchAccountAdmin = repo
		jiaowuSvc.BindCatalogRepo(jiaowustore.NewCatalogPGRepo(pgPool))
	} else {
		repo := jiaowustore.NewFetchAccountMemoryRepo()
		jiaowuSvc.BindFetchAccountPool(repo)
		fetchAccountAdmin = repo
		jiaowuSvc.BindCatalogRepo(jiaowustore.NewCatalogMemoryRepo())
	}
	if id.jwSrc != nil {
		// 取数账号的 st 用整套 auth cookie 换，不进 TGTManager 的用户级保管。
		jiaowuSvc.BindFetchAccountSTIssuer(bridge.NewFetchAccountST(id.jwSrc))
		// 两种能力共用同一个桥：
		//   - SessionIssuer：direct 形态下用已保管 tgt 换 ASPSESSIONID（要求能到 jiaowu）
		//   - TGTRefresher：续期回调走真正的 tgt 续期
		//   - JiaowuSTIssuer：vpn 形态下用已保管 tgt 换教务 st，回投编码 caslogin
		//     建网关侧教务会话（校外取课表等需登录页必需）
		// vpn 形态的**网关票**仍只能由客户端真实登录产生，后端换不到；
		// 这里补的是「教务会话」，两者不是一回事。
		bridge := bridge.NewJiaowuSession(id.jwSrc)
		jiaowuSvc.BindSessionIssuer(bridge)
		jiaowuSvc.BindTGTRefresher(bridge)
		jiaowuSvc.BindJiaowuSTIssuer(bridge)
	}
	jiaowu.RegisterAccel(engine, jiaowuSvc)
	jiaowu.RegisterCatalog(engine, jiaowuSvc)
	// 回传缓存子域（#40/#41/#32/#34）：把缓存层与 schema 校验器注入教务子域，
	// 再挂 GET/POST/DELETE /school/jiaowu/cache/:dataType。
	//
	// 这两件能力都是「有则启用、无则端点回 503」的可选依赖：
	//   - cache 为 nil：没配 REDIS_ADDR，纯缓存语义无处落地；
	//   - schema 编译失败：意味着某类回传永远不会被校验，宁可让端点不可用，
	//     也不能放未校验的数据进缓存。
	cacheSubdomainReady := false
	if infra.cache != nil {
		validator, verr := jiaowu.NewSchemaValidator()
		if verr != nil {
			// fail-fast 的边界：这里不让整个进程起不来（其它子域不受影响），
			// 但必须显式告警且不挂缓存路由——挂上去也只会写入未校验数据。
			logger.Error("回传缓存子域未启用：schema 校验器编译失败", "err", verr)
		} else {
			jiaowuSvc.BindCache(infra.cache)
			jiaowuSvc.BindSchemaValidator(validator)
			jiaowu.RegisterCache(engine, jiaowuSvc)
			cacheSubdomainReady = true
		}
	}
	if !cacheSubdomainReady {
		logger.Warn("回传缓存端点未挂载：需要 REDIS_ADDR 且 schema 全部编译通过",
			"cache_configured", infra.cache != nil)
	}

	// 校内/校外状态（#16）：用独立命名空间的 presenceStore（不再临时 NewMockTicketStore——
	// 那会让上报状态在配了 Redis 的生产里也丢，且与 tgt 争同一个 key）。
	// 后端配置先用常量 ModeDirect、陈旧阈值显式传 5 分钟；两者若要可配置需扩 config，
	// 属后续 effort，本期不动 config 以免超出票范围。
	presenceSvc := presence.New(infra.presenceStore, clock, presence.ModeDirect, 5*time.Minute)
	presence.Register(engine, presenceSvc)

	// ── 学工周点名（考勤签到 /signTask）──────────────────────────
	//
	// 学工移动端 sign-in 子应用的只读接口 + 客户端现场签到/签退转发。
	// 用服务端保管的 go-admin-tgt 现换学工 token（bridge 内部缓存 10 分钟）；
	// 没有 tgt 保管能力（缺 TICKET_KEY/Redis）时不挂路由，避免 404 误导。
	if id.tgtMgr != nil && infra.doer != nil {
		tokenSource := bridge.NewXSGZTokenSource(id.tgtMgr, infra.doer)
		signTaskSvc, serr := xsgz.NewSignTaskService(xsgz.SignTaskServiceOptions{
			Doer:   infra.doer,
			Tokens: tokenSource,
			Logger: logger,
		})
		if serr != nil {
			logger.Warn("学工周点名端点未挂载：初始化失败", "err", serr)
		} else {
			xsgz.RegisterSignTask(engine, signTaskSvc)
			logger.Info("学工周点名已装配：/school/xsgz/sign-task/{my-tasks,detail,sign-in,attachment}")
		}

		// 学工 PC 端三个子应用：请假 / 校外住宿（走读）/ 文件查询。
		// 这几个子应用要求 token 先经过 EnterHall；PortalService 内部按 token 缓存做一次。
		portalSvc, perr := xsgz.NewPortalService(xsgz.PortalServiceOptions{
			Doer:   infra.doer,
			Tokens: tokenSource,
			Logger: logger,
		})
		if perr != nil {
			logger.Warn("学工 PC 子应用端点未挂载：初始化失败", "err", perr)
		} else {
			xsgz.RegisterPortal(engine, portalSvc)
			logger.Info("学工 PC 子应用已装配：/school/xsgz/{leave,day-boarder,file-query}/*")
		}
	} else {
		logger.Warn("学工周点名 / PC 子应用端点未挂载：需要 tgt 保管（TICKET_KEY + Redis）")
	}

	// 用户任务板：把 EOL 课程学习平台的作业汇总成用户可见的列表。
	//
	// P0 只挂 board 与 sync 两条路由，**刻意不接** webvpn 票库与推送：
	//   - 配方端点（GET /school/tasks/recipes）属 P1，需要票库取网关票；
	//   - 推送属 P3，需要 APNs/FCM 发送器。
	// 这样 P0 的全部逻辑（判新、指纹、幂等、用户态隔离）都能裸跑测试，
	// 不依赖任何外部凭据——这正是先做 P0 的原因。
	//
	// 存储：配了 DATABASE_URL 走 PG（迁移 0017 建表），否则内存。
	// 两者行为由 store_pg_test.go 的契约测试锁住（同一套场景跑两个实现）。
	var tasksStore tasks.Store
	storeKind := "memory"
	if pgPool != nil {
		tasksStore = tasks.NewPGStore(pgPool, clock.Now)
		storeKind = "postgres"
	} else {
		tasksStore = tasks.NewMemoryStore()
		logger.Warn("任务板使用内存存储：未配置 DATABASE_URL，重启即丢")
	}
	tasksSvc := tasks.New(tasksStore).WithClock(clock.Now)

	// 推送通道（P3）：当前统一使用 NoopSender。
	//
	// P3 的范围是「把推送的决策链路做实」——判新、该不该推、推什么内容、
	// 节流与静默——这些全部被 push_test.go 覆盖。真实 FCM 通道属 P4：
	// 它需要新增 config 项（凭据路径）与 OAuth2 换取逻辑，且证书属部署环境，
	// 不该成为开发与 CI 的前置条件。
	//
	// Noop 不是「没实现」而是刻意的默认：它让整条链路在无证书环境可测，
	// P4 只需替换 sender 实现，业务判断一行不用改。
	// 推送通道：配了 FCM 凭据且开关打开时用真实 FCM，否则 Noop。
	//
	// 三层判定（任何一层不满足都退回 Noop，且日志说明原因）：
	//  1. FCM_SEND_ENABLED：总开关，便于灰度与紧急关停；
	//  2. FCM_CREDENTIALS_JSON：service account 全文（环境变量注入，不落文件）；
	//  3. 凭据能被解析、私钥可用、project_id 可确定。
	//
	// Noop 不是「没实现」而是刻意的降级：它让「判新 → 该推 → 组装通知」
	// 这条链在任何环境都可测，且 BizLogic 不需要为「有没有证书」分支。
	switch {
	case !cfg.FCMSendEnabled:
		tasksSvc.WithPush(tasks.NoopSender{Logf: func(format string, args ...any) {
			logger.Info("推送（Noop）："+format, args...)
		}}, time.Local)
		logger.Info("推送通道：NoopSender（FCM_SEND_ENABLED=false）")
	case cfg.FCMCredentialsJSON == "":
		tasksSvc.WithPush(tasks.NoopSender{Logf: func(format string, args ...any) {
			logger.Info("推送（Noop）："+format, args...)
		}}, time.Local)
		logger.Info("推送通道：NoopSender（未配置 FCM_CREDENTIALS_JSON）")
	default:
		fcm, err := tasks.NewFCMSender(cfg.FCMCredentialsJSON, cfg.FCMProjectID, infra.doer)
		if err != nil {
			// 不因推送配置错误拒绝启动：推送是可降级能力，
			// 让它拖垮整个服务不合理。如实告警并退回 Noop。
			logger.Error("FCM 凭据无效，推送退回 Noop", "err", err.Error())
			tasksSvc.WithPush(tasks.NoopSender{Logf: func(format string, args ...any) {
				logger.Info("推送（Noop）："+format, args...)
			}}, time.Local)
		} else {
			// 深夜静默用业务时区（东八区），**不用 time.Local**：
			// 生产镜像是 distroless 且未设 TZ，time.Local 实际是 UTC，
			// 会让「22:00–08:00 静默」变成东八区 06:00–16:00 静默。
			// 见 internal/platform/biztime 的说明。
			tasksSvc.WithPush(fcm, biztime.Zone)
			// 打印 sender 解析后的实际 project，而不是 cfg 里的原始值：
			// FCM_PROJECT_ID 留空时会从凭据里取，日志该反映真值。
			logger.Info("推送通道：FCM 已启用", "project", fcm.Project())
		}
	}

	// 配方下发（P2）需要网关票。tasks 包只声明窄接口 TicketProvider，
	// 由这里把 jiaowu 的取票能力适配过去——两个子域互不 import。
	//
	// userID 在 tasks 侧是 int64，而 jiaowu 侧用 string，适配器负责转换。
	// 注意只在有票库时接：没票库时 recipes 会返回 session=unavailable，
	// 这是如实汇报（客户端据此引导重登），比下发死链好。
	if infra.webvpnStore != nil {
		tasksSvc.WithTicketProvider(tasksTicketAdapter{jiaowu: jiaowuSvc, logger: logger})
		// EOL 的 CAS 会话预热：用网关票经 auth 换 ST 再回投 EOL /LoginCAS，
		// 拿到 EOL 会话 Cookie 后配方改发「直连 EOL 地址 + 会话 Cookie」。
		tasksSvc.WithEOLSessionWarmer(tasks.NewEOLSessionWarmer(infra.doer, schoolauth.DecryptYWTB))
		logger.Info("任务板配方已接入网关票与 EOL 会话预热：GET /school/tasks/recipes 可下发取数配方")
	} else {
		logger.Warn("任务板配方未接入网关票：recipes 将返回 session=unavailable")
	}

	tasks.Register(engine, tasksSvc)
	logger.Info("任务板已装配：board/recipes/sync + devices/push（5 条路由）", "store", storeKind)

	// 校外访问：客户端交上来的 wengine_vpn_ticket 按用户加密保管，
	// 后端用它经编码地址代取教务页（不需要 tgt、不需要教务 st）。
	//
	// 票的来源只能是客户端真实登录网关——后端换不到（见 schoolauth 里删除
	// IssueGatewayCookies 的说明）。所以这里只做保管与代取，绝不自造票。
	if infra.webvpnStore != nil {
		jiaowuSvc.BindWebVPNTicketStore(bridge.NewWebVPNTicketStore(infra.webvpnStore, platform.NewAESCipher(cfg.TicketKey+":webvpn")))
		jiaowu.RegisterWebVPN(engine, jiaowuSvc)
	} else {
		logger.Warn("WebVPN 代取端点未挂载：需要可用的票据存储")
	}

	// ── 学校二课（#71 / spec-学校二课接入.md）─────────────────────
	//
	// 后端只做「请求配方下发」与「记录」，对二课零出站、零凭据。
	// 配方与写类端点只依赖包级静态表（当前只读）+ 审计，不依赖 Redis/schema，
	// 故无条件挂载；读副本三条端点才需要缓存与 schema 校验，走与教务同款的降级 gate。
	//
	// 两个降级分支都必须「告警 + 不挂对应路由 + 进程照常起」，绝不静默降级，
	// 也绝不因可选依赖缺失让整个进程起不来（其它子域不受影响）。
	secondclassSvc := secondclass.New(secondclass.Options{
		Clock:  clock,
		Logger: logger,
		Audit:  auditStore,
	})

	// ── 回灌票据：防「任意登录用户灌任意内容」 ───────────────────
	//
	// 票据由 cacheMiss 下发（见 secondclass.cacheMiss），回灌时必须带上。
	// 严格一次性、15 分钟有效、绑定签发者。
	//
	// 需要：masterKey（派生票据密钥）+ ledger（一次性消费判定）。
	// ledger 落 PG 而不是 Redis——缓存层在未配 Redis 时降级为空，
	// 那时「一次性」无法保证；落库后即使没有缓存也挡得住重放。
	if cfg.AuthKey != "" && pgPool != nil {
		ledger := scstore.NewIngestTicketPGRepo(pgPool)
		secondclassSvc.BindIngest([]byte(cfg.AuthKey), ledger)
		logger.Info("二课回灌票据已启用：一次性 + 15 分钟有效 + 绑定签发者")
	} else {
		logger.Warn("二课回灌票据未启用：回灌端点将一律拒绝",
			"has_auth_key", cfg.AuthKey != "", "has_pg", pgPool != nil)
	}

	// 写类配方端点：无条件可用。没配 Redis 时客户端仍能拿到「怎么请求」的配方。
	secondclass.RegisterRecipe(engine, secondclassSvc)

	secondclassCacheReady := false
	if infra.cache != nil {
		validator, verr := secondclass.NewSchemaValidator()
		if verr != nil {
			// schema 编译失败意味着某类回传永远不会被校验，宁可不挂记录端点，
			// 也不能放未校验的数据进缓存（与教务同款 fail-fast 边界）。
			logger.Error("二课记录端点未启用：schema 校验器编译失败", "err", verr)
		} else {
			secondclassSvc.BindCache(infra.cache)
			secondclassSvc.BindSchemaValidator(validator)
			secondclass.RegisterCache(engine, secondclassSvc)
			secondclassCacheReady = true
		}
	}
	if !secondclassCacheReady {
		logger.Warn("二课记录端点未挂载（写类配方端点仍可用）：需要 REDIS_ADDR 且 schema 全部编译通过",
			"cache_configured", infra.cache != nil)
	}

	// ── i川农（PU）token 托管 ────────────────────────────────────────
	//
	// 二课平台要 x-access-token，客户端登录 i川农后拿到它，交给后端保管，
	// 后端才能代取二课数据。与 /school/webvpn-session 完全同构。
	//
	// 只有配了票据存储才挂：否则 POST 会回 503（比 404 更容易被误判成
	// 「功能坏了」），所以干脆不注册这组路由。
	if infra.puTokenStore != nil {
		secondclassSvc.BindPUTokenStore(
			bridge.NewPUTokenStore(infra.puTokenStore, platform.NewAESCipher(cfg.TicketKey+":putoken")),
		)
		secondclass.RegisterPUToken(engine, secondclassSvc)
		logger.Info("i川农 token 托管已装配：POST/GET/DELETE /school/secondclass-session（token 只进不出）")
	}

	// ── 身份域路由 ────────────────────────────────────────────────
	//
	// 登录/登出走编排层 flow（它负责「登录成功后签发会话」），
	// 画像读取与修改走 user 子域。身份全部来自 context，不读请求体里的 userID。
	if id.store != nil {
		if id.loginSvc != nil && id.sessionSvc != nil && id.userSvc != nil {
			// 注入 UserRepo 以记录登录审计（IP/设备/时间，issue #29）。
			flowSvc := identityflow.New(id.loginSvc, id.sessionSvc, id.userSvc, clock).WithUserRepo(id.store)
			// 账号自助管理（绑定邮箱 / 注销解绑）要读写登录方式。
			flowSvc.WithLoginMethods(id.store)
			if id.jwSrc != nil {
				// 登出时清掉学校凭据（tgt）：ADR-0001 第 3 条「退出登录即清除」。
				// 用同一个桥，它的 ClearCredential 直接委托 TGTManager.Clear。
				flowSvc.WithCredentialCleaner(bridge.NewJiaowuSession(id.jwSrc))
			}
			identityflow.Register(engine, flowSvc, httpStack.tokenV)
			// 账号自助管理：登录设备 / 绑定邮箱 / 改密码 / 冻结 / 注销。
			// 与上面同一套 App 会话口径；身份只从 context 取。
			identityflow.RegisterAccount(engine, flowSvc)
			logger.Info("身份域账号管理已装配：设备 3 条 + 邮箱 2 条 + 密码 1 条 + 冻结/解冻 2 条 + 注销 1 条")
		}
		if id.userSvc != nil {
			// 本人端点挂普通 engine；按学号读画像属于管理台，挂到下面的
			// adminGroup（ScopeAdmin + AdminOnly）。两者不可混挂：
			// 早先整个 Register 都挂在 engine 上，导致任意 role=0 的 App
			// 会话可读全校学生画像（spec-身份域与平台底座:72 只允许管理员）。
			identityuser.RegisterPublic(engine, id.userSvc, server.CurrentUserID)
		}
	}

	// ── 定时循环 ──────────────────────────────────────────────────
	//
	// 定时续期循环：调度器只挑候选/错峰，真正执行换票交给 Service.RenewFor（经出站闸口）。
	// ctx 由 App 持有，Shutdown 时 cancel + Stop，保证优雅关停、不留悬挂 goroutine。
	renewCtx, cancelRenew := context.WithCancel(context.Background())
	d.cancelRenew = cancelRenew
	d.renewDone = scheduler.Run(renewCtx, renewInterval, jiaowuSvc.RenewFor)

	// 缓存回灌循环：Redis 不可用期间写入内存的条目，在恢复后按限速（每秒 N 条）
	// 慢慢同步回 Redis，避免恢复瞬间把 Redis 打满。无缓存时退化为空循环。
	if infra.cache != nil {
		d.flushDone = runCacheFlusher(renewCtx, infra.cache, logger)
	}

	// ── 天气小功能（internal/extras/weather）─────────────────────
	//
	// 定时拉三校区天气写入缓存；接口只读缓存，缓存空由预热/定时填充。
	// 复用 renewCtx：Shutdown 时 cancel 即停（与续期/回灌同一生命周期）。
	// 城市 ID 走配置，空串回落到实测默认值（见 weather.DefaultCityCatalog）。
	weatherCities := weather.DefaultCityCatalog()
	if cfg.WeatherCityYaan != "" {
		weatherCities.Yaan = cfg.WeatherCityYaan
	}
	if cfg.WeatherCityChengdu != "" {
		weatherCities.Chengdu = cfg.WeatherCityChengdu
	}
	if cfg.WeatherCityDujiangyan != "" {
		weatherCities.Dujiangyan = cfg.WeatherCityDujiangyan
	}
	weatherSvc := weather.New(weather.Options{
		Source:          weather.NewHTTPSource(infra.doer, cfg.WeatherAPIBase),
		Cache:           weather.RedisCache(infra.cache), // nil → service 内部用内存兜底
		Cities:          weatherCities,
		Clock:           clock,
		TTL:             time.Duration(cfg.WeatherCacheTTLMin) * time.Minute,
		RefreshInterval: time.Duration(cfg.WeatherRefreshMin) * time.Minute,
		Logger:          logger,
	})
	// 只在真实出站（HTTPEnforce=true，生产默认）时启动后台预热+刷新。
	// 关掉出站闸口的测试/骨架环境用 MockHTTPDoer，不该有网络任务污染其零出站断言。
	if cfg.HTTPEnforce {
		d.weatherDone = weatherSvc.Run(renewCtx) // goroutine 内先预热，再周期刷新
	}

	// ── 内容域（map #43 / Spec 六类常见功能）─────────────────────
	//
	// 装配要点：
	//   - 读者视图由装配层注入：内容域不 import 身份域，只声明需要哪些事实。
	//   - 管理端挂在**独立路由组**上：全局中间件只校验会话存在与有效，
	//     这里再叠一层 admin scope 与角色门槛。两者缺一不可——
	//     scope 回答「这套令牌是不是给管理台签的」，role 回答「这个人够不够格」。
	// ── 统一内容流 ────────────────────────────────────────────
	//
	// 把二课帖子/学校通知/农屿活动/用户帖子/广告合成一条时间线。
	//
	// **必须在 post / announcement 之前装配**：那两个域的写路径要通过钩子
	// 把内容同步进流（见下方 SetFeedHook）。若 feed 晚于它们创建，
	// 就没有 feedSvc 可供注入。
	//
	// 存储：配了 DATABASE_URL 走 PG（迁移 0020），否则内存。
	// 两者行为由 feed/store/feed_pg_test.go 的契约测试锁住。
	//
	// 注意：**活动与广告尚未实现**（字段结构待定），
	// sourceSpecs 里标了 implemented=false，写入会被拒绝。
	var feedSvc *feed.Service
	// feedReviewSvc 供下方 admin 段挂 /admin/feed/review 使用。
	// 单独留一个变量是因为 feedSvc 是在 if 块内赋值的，
	// 而挂载点在 if 块外——直接引用会拿到块内的局部作用域。
	var feedReviewSvc *feed.Service
	if pgPool != nil {
		feedRepo, ferr := feedstore.NewFeedPGRepo(context.Background(), pgPool, clock.Now)
		if ferr != nil {
			logger.Error("内容流仓储构造失败，内容流未装配", "err", ferr.Error())
		} else {
			feedSvc = feed.New(feedRepo).WithClock(clock.Now)
			// 画像：偏好存储 + 用户学院专业 + 专业关键词。
			// 三者都就位才能算冷启动偏好；缺任一个时画像能力降级为不可用
			// （/feed/affinity 会返回 503，而不是给错的推荐）。
			affinityRepo := feedstore.NewAffinityPGRepo(pgPool, clock.Now)
			kwRepo := feedstore.NewPGKeywordRepo(pgPool)
			feedSvc = feedSvc.WithAffinity(feed.AffinityOptions{
				Repo:     affinityRepo,
				Profiles: &pgProfileProvider{pool: pgPool},
				Keywords: &pgKeywordProvider{
					repo:   kwRepo,
					fallbk: newMemoryKeywordProvider(),
				},
			})
			// 回灌票据验证：把二课域的票据能力接到内容流。
			// 未启用票据时 feed 侧会拒绝所有回灌（fail-closed）。
			if secondclassSvc.IngestEnabled() {
				feedSvc = feedSvc.WithIngestTickets(
					feedIngestVerifier{svc: secondclassSvc})
				// 刷新能力：/feed 判定数据过期时下发配方 + 票据。
				// 依赖票据机制已启用——否则签不出票，刷新等于无效。
				feedSvc = feedSvc.
					WithIngestState(feedstore.NewIngestStatePGRepo(pgPool, clock.Now)).
					WithRecipes(&feedRecipeProvider{svc: secondclassSvc})
			}
			// 管理端核对：随机抽 + 人工确认（后端不出站）。
			feedSvc = feedSvc.WithReview(feedstore.NewReviewPGRepo(pgPool))
			feedSvc = feedSvc.WithLogger(logger)

			feed.Register(engine, feedSvc)
			feed.RegisterAffinity(engine, feedSvc)
			// feed.RegisterReview 刻意**不在这里挂**：
			// 它的路径是 /admin/feed/review，属于管理端，必须挂在 adminGroup
			// （ScopeAdmin + AdminOnly）下。见下方 admin 段。
			//
			// 这里只把 svc 存下来供那边使用。
			feedReviewSvc = feedSvc
			logger.Info("内容流已装配：GET /feed + GET /feed/:id + POST /feed/secondclass/activities + 画像 4 条 + 核对 2 条",
				"store", "postgres", "search_index", feedRepo.TrgmReady(),
				"ingest_ticket", secondclassSvc.IngestEnabled(),
				"refresh", feedSvc.HasRefresh())
		}
	} else {
		feedSvc = feed.New(feed.NewMemoryRepo()).WithClock(clock.Now)
		// 无 PG 时用内存画像存储与内置关键词表：本地开发仍能跑通推荐逻辑。
		feedSvc = feedSvc.WithAffinity(feed.AffinityOptions{
			Repo:     feed.NewMemoryAffinityRepo().WithClock(clock.Now),
			Profiles: nil, // 没有身份库，走纯先验
			Keywords: newMemoryKeywordProvider(),
		})
		feed.Register(engine, feedSvc)
		feed.RegisterAffinity(engine, feedSvc)
		logger.Warn("内容流使用内存存储：未配置 DATABASE_URL，重启即丢")
	}

	announcementSvc := announcement.New(announcement.Options{
		Repo:  repos.Announcements,
		Clock: clock,
	})
	announcement.RegisterPublic(engine, announcementSvc, newAnnouncementViewerOf(id.profileResolver))

	// 对象存储：配了 MINIO_ENDPOINT 就用真实 MinIO，否则回落内存实现（见 buildObjectStore）。
	objectStore, objectStoreKind, err := buildObjectStore(cfg, logger)
	if err != nil {
		// 此时续期循环已经启动，直接 return 会留下悬挂的 goroutine 与未释放的 ctx。
		cancelRenew()
		if id.store != nil {
			_ = id.store.Close()
		}
		return d, err
	}
	if id.userSvc != nil && objectStore != nil {
		id.userSvc.BindObjectStore(objectStore)
		if serr := id.userSvc.SeedDefaultAvatars(context.Background()); serr != nil {
			logger.Warn("写入默认头像到对象存储失败（读时将按需回填）", "err", serr)
		} else {
			logger.Info("默认头像已同步至对象存储", "impl", objectStoreKind, "count", identityuser.DefaultAvatarCount)
		}
	}

	// 帖子域（map #43 / Spec 六类常见功能）。
	//
	// 读者侧两条是**公开读**（未登录也能看列表与详情），写侧十一条需要会话。
	// 两者都挂在 engine 上——写侧的保护来自全局鉴权中间件，但每个写 handler
	// 仍会自己 fail-closed 取用户（双保险，不假设中间件一定生效）。
	//
	// 缓存只在配了 Redis 时注入；未配时帖子域按「无缓存直查」处理。
	// 必须传适配器而不是 *RedisCache：业务域只认 Get/Set/Delete。
	var postCacheOpt post.Cache
	if infra.cache != nil {
		postCacheOpt = bridge.NewPostCache(infra.cache)
	}
	// 类型字段规则：配了 PG 就从 post_type_rule 表现查（管理员加类型立刻生效），
	// 没配库时用内存种子（与迁移里的种子一致，由测试守着不漂移）。
	//
	// 为什么规则不缓存：规则表量极小（每类型几行）、低频写，
	// 而缓存会让「管理员刚加的字段要求」要等重启才生效——那是最难解释的一类
	// 运维现象。真成为热点时应在装配层加带失效的缓存，而不是塞进仓储。
	var detailRules post.DetailRuleRepo
	if pgPool != nil {
		detailRules = store.NewDetailRulePGRepo(pgPool)
	} else {
		detailRules = store.NewSeedDetailRules()
	}

	// 类型规则标签（post_rule 表）：带 need_review 标签的类型发帖后必定待审
	// （不进公开列表与 feed）。与字段规则同一数据驱动口径：管理员改表立刻生效。
	var postRules post.PostRuleRepo
	if pgPool != nil {
		postRules = store.NewPostRulePGRepo(pgPool)
	} else {
		postRules = store.NewSeedPostRules()
	}

	clickDedup := newClickDedup(infra.cache, clock)
	// 敏感词库的仓储与缓存：配了 PG 才启用。
	// 声明在这里是为了能在下面 adminGroup 建好之后挂端点。
	var (
		moderationWordsRepo post.ModerationWordRepo
		moderationWordCache *post.ModeratorCache
	)
	postSvc := post.New(post.Options{
		Repo:          repos.Posts,
		Clock:         clock,
		ObjectStore:   objectStore,
		Cache:         postCacheOpt,
		Logger:        logger,
		DetailRules:   detailRules,
		RuleTags:      postRules,
		ClickDedup:    clickDedup,
		ActorProfiles: postActorProfilesOf(pgPool),
	})

	// 机器审核：从 moderation_words 表读词库，构建前缀树。
	//
	// 用 ModeratorCache 而不是每次现读：词库是万级量级，每次发帖都
	// 拉全表 + 建树不可接受。缓存靠管理端显式失效（加词后立刻生效），
	// 而不是 TTL——TTL 到期的重建时机不可控，可能正好在流量高峰。
	//
	// 没配库时不启用审核（fail-open）：本地开发不该因为缺词库就发不出帖。
	if pgPool != nil {
		wordRepo := store.NewModerationWordPGRepo(pgPool)
		if wordRepo != nil {
			modCache := post.NewModeratorCache(func() ([]string, error) {
				return wordRepo.ListEnabled(context.Background())
			})
			modCache.SetErrorHandler(func(err error) {
				// 加载失败只记日志：审核器故障不该让发帖失败（fail-open）。
				logger.Warn("加载敏感词库失败，本次不审核（fail-open）", "err", err.Error())
			})
			postSvc.BindModerator(modCache)
			logger.Info("帖子机器审核已启用（前缀树，词库按需加载）")
			// 词库管理端点延迟到 adminGroup 建好之后再挂（见下方 admin 段），
			// 这里只把两个对象存下来。
			moderationWordsRepo = wordRepo
			moderationWordCache = modCache
		}
	}
	post.RegisterPublic(engine, postSvc, currentUserIDOf)
	post.RegisterSession(engine, postSvc, currentUserIDOf)
	// 评价专用查询：**需要会话**（与 /posts 公开读不同）。
	// 路径 /posts/reviews/*——在 gin v1.11.0 上实测与 /posts/:id 可共存
	// （静态段优先），早先「会 panic」的注释已过时，详见 review_handler.go。
	// 挂 engine 上靠全局鉴权保护，handler 内部再 fail-closed 一次。
	post.RegisterReviewQueries(engine, postSvc, currentUserIDOf)
	logger.Info("帖子域已装配：读者侧 2 条 + 会话侧 11 条（含附件上传）")

	// 农屿活动域（独立前端 dist 托管 + 动态物理临时表 + 临时后端 API）。
	activitySvc := activity.New(activity.Options{
		Repo:        repos.Activities,
		ObjectStore: objectStore,
		Clock:       clock,
	})
	activity.RegisterPublic(engine, activitySvc)
	activity.RegisterSession(engine, activitySvc, currentUserIDOf)
	logger.Info("活动域已装配：公开/页面托管 6 条 + 会话记录 2 条")

	// 把「帖子/公告/活动 变更 → 同步进内容流」接上。
	//
	// 用适配器而不是让域直接依赖 feed：业务域只声明「发生了什么」，
	// 翻译成语义字段（标题/摘要/时间）是编排层的活。
	if feedSvc != nil {
		postSvc.SetFeedHook(feedPostAdapter{
			svc: feedSvc,
			// 作者名从 user_profiles 补：帖子域只存 AuthorID。
			// 无 PG 时用 nil（进流时 authorName 为空，不影响其它功能）。
			names:  authorNamesOf(pgPool),
			logger: logger,
		})
		announcementSvc.SetFeedHook(feedAnnouncementAdapter{svc: feedSvc, logger: logger})
		activitySvc.SetFeedHook(feedActivityAdapter{svc: feedSvc, logger: logger})
		logger.Info("内容流写侧已接上：帖子发布/删除 + 公告发布/撤回 + 活动发布/下架")
	}
	wireContentRanking(feedSvc, postSvc, clickDedup, &d, logger)

	// 皮肤包上传 / 下载服务（issue #53 / ADR-0003、0004、0006）。
	//
	// 落点：包体 zip 存对象存储（配了 MINIO_ENDPOINT 就是 MinIO，否则内存实现），
	// 元数据与「全局单指针」存 Postgres（配了 DATABASE_URL）/ 内存实现。
	// 二者与帖子域共用同一个 objectStore 与 repos 切换口径，不另起一套存储。
	//
	// App 侧三条只读路由挂在 engine 上：免用户会话（已加入 publicReadablePaths），
	// 但仍要过 NY1 请求签名中间件——客户端首帧后拉取目录/包体时可能尚未登录，
	// 但必须证明来自持有密钥的客户端。B 端上传走 /admin/*（见下方 adminGroup）。
	skinSvc := skin.New(skin.Options{
		Repo:        repos.Skins,
		ObjectStore: objectStore,
		Clock:       clock,
		Logger:      logger,
	})
	skin.RegisterPublic(engine, skinSvc)
	logger.Info("皮肤域已装配：App 侧 3 条只读（目录/详情/包体）")

	// ── 应用发布域（Spec #80）─────────────────────────────────────
	//
	// 三个只读端点 + 一个管理端上传。与皮肤域刻意不同的两处：
	//  1. **不进 publicReadablePaths**：查版本与下包都要有效 App 会话
	//     （维护者决定：基本所有业务都要认证）；签名仍由全局中间件要求。
	//  2. **不做激活指针**：「最新」= versionCode 最大者。
	releaseSvc := release.New(release.Options{
		Repo:        repos.Releases,
		ObjectStore: objectStore,
		Clock:       clock,
		Logger:      logger,
		Differ:      release.NewHDiffPatchDifferFromEnv(),
	})
	release.RegisterSession(engine, releaseSvc)
	logger.Info("应用发布域已装配：App 侧 3 条只读（最新版本/最新包/指定版本包）")

	// ── 关于农屿域 ──────────────────────────────────────────────
	//
	// 版本历史 / 荣誉 / 开发人员 / 协议条款，全部 App 侧只读、管理端写入。
	// 与发布域同一口径：**不进 publicReadablePaths**（所有业务都要认证），
	// 签名仍由全局中间件要求。
	//
	// 「当前版本」标记通过注入函数现取，about 域不 import release 域：
	// 它只要一个 versionCode，为此建立域间依赖会把历史读路径绑到发布域的
	// 全部细节上。取不到（未配发布仓储）时所有条目 current=false，历史照常返回。
	aboutSvc := about.New(about.Options{Repo: repos.About})
	about.RegisterSession(engine, aboutSvc, func(c *gin.Context) (int64, bool) {
		rec, err := releaseSvc.Latest(c.Request.Context(), c.Query("applicationId"))
		if err != nil || rec == nil {
			return 0, false
		}
		return rec.VersionCode, true
	})
	// 发布成功 → 同步一条版本历史（「关于」页的 /about/history 数据源）。
	// 只对客户端本体的 applicationId 同步：其它应用（将来可能的其它包名）
	// 不应污染农屿自己的版本历史。
	//
	// 由装配层翻译事件（release 域与 about 域互不 import），与帖子域
	// NotifyHook 同一手法。失败只记日志，不影响发布本身——版本历史是旁路。
	releaseSvc.SetPublishedHook(func(hctx context.Context, ev release.PublishedEvent) {
		if ev.AppID != clientAppID {
			return
		}
		if err := aboutSvc.SyncHistoryFromRelease(hctx, about.ReleaseHistoryInput{
			VersionCode: ev.VersionCode,
			VersionName: ev.VersionName,
			Changelog:   ev.Changelog,
			ReleasedAt:  ev.PublishedAt,
		}); err != nil {
			logger.Warn("发布成功后同步版本历史失败（不影响发布）",
				"versionCode", ev.VersionCode, "versionName", ev.VersionName, "err", err.Error())
		}
	})
	logger.Info("关于域已装配：App 侧 4 条只读（历史/荣誉/人员/协议）")

	// ── 新手引导配置域 ──────────────────────────────────────────
	//
	// GET  /guides/:key       取一份引导覆盖层配置
	// POST /guides/:key/seen  上报已看 / 已跳过（多设备同步首次状态）
	//
	// 与「关于」域同一口径：**用户会话必需**（不进 publicReadablePaths）。
	// 客户端按本地 seenVersion < version 决定是否展示，服务端只做存储与校验。
	guidesSvc := guides.New(repos.Guides)
	guides.RegisterSession(engine, guidesSvc, currentUserIDOf)
	// 管理端写配置：PUT /guides/:key（挂 adminGroup，见下方管理端段）。
	logger.Info("引导配置域已装配：App 侧 2 条（取配置 / 上报已见）")

	// ── 校内网站清单域 ────────────────────────────────────────────
	//
	// GET /school/sites 返回纯站点清单（客户端只认 data）；cookie 与 WebVPN
	// 通过独立端点按需取，不混进清单。全部需要会话 + 全局 NY1 签名。
	sitesOpts := sites.Options{
		Repo:    repos.Sites,
		Fetcher: sites.NewCookieFetcher(infra.doer),
		Cipher:  infra.cipher,
	}
	if infra.cache != nil {
		sitesOpts.Cache = infra.cache
	}
	sitesSvc := sites.New(sitesOpts)
	sites.RegisterSession(engine, sitesSvc)
	logger.Info("校内网站域已装配：App 侧 2 条只读（清单/按请求链路取 cookie 并缓存）")

	// 用户行为埋点（map #43 / Spec 六类常见功能）。
	//
	// 三条硬约束都在业务侧兜住：信封统一、脱敏三步顺序、缓冲满不返 503。
	// 这里只负责构造与注册。
	trackSvc := track.New(track.Options{
		Repo:  repos.Track,
		Clock: clock,
	})
	track.Register(engine, trackSvc, currentUserIDOf)
	d.trackSvc = trackSvc
	logger.Info("埋点域已装配：上报端点 1 条")

	// ── 教室楼栋地址域 ──────────────────────────────────────────
	//
	// 读者侧（lookup / buildings / 详情）需要登录鉴权：走全局会话中间件，
	// 已从 publicReadablePaths 移除（2026-11-23，含校内坐标与路线按身份提供）。
	// 管理端挂在 adminGroup 上（见下方 admin 段），由装配层做会话 + 角色门槛。
	//
	// 粒度是**楼栋**不是教室：`10-B201`/`10-B213` 都归到「十教B」，
	// 归一化规则在 classroom.ParseKey（纯函数，有单测守着）。
	classroomSvc := classroom.New(classroom.Options{
		Repo:  repos.Buildings,
		Clock: clock,
	})
	classroom.RegisterPublic(engine, classroomSvc)
	logger.Info("教室地址域已装配：读者侧 3 条（lookup / buildings / building 详情）")

	// ── 校区底图（spec-教室地图底图与像素坐标.md）──────────────────
	//
	// 底图是「管理员按像素录点、用户看经纬度」的公共基准：
	//   管理员看的是拼接底图，凭经纬度无法判断位置对不对；
	//   客户端要把点画在图上，就需要像素与经纬度之间的可复用换算。
	//
	// 换算参数**存在数据库**而不是写死代码：只有雅安做过人工标定，
	// 成都/都江堰没有。写死会逼实现者给未标定的校区伪造公式或复用雅安参数，
	// 两者都会静默产出错误坐标；放进表里，「未标定」就是可显式判定的状态。
	//
	// 图字节放对象存储、读取走**后端流式代理**（不 PresignGet）：
	// 底图是校内地理数据，不把 MinIO 暴露公网、无 CORS、无预签名过期窗口，
	// 端到端测试也不必起 MinIO（与皮肤包域同一判断）。
	//
	// 任一依赖缺失（未配对象存储/仓储）时不挂路由，但**不影响**上方楼栋查询——
	// 与二课域「可选依赖不拖死核心功能」同一口径。
	if objectStore != nil && repos.Maps != nil {
		classroomSvc.BindMaps(classroom.MapOptions{
			Repo:  repos.Maps,
			Store: objectStore,
		})
		classroom.RegisterMapRoutes(engine, classroomSvc)
		logger.Info("校区底图已装配：读者侧 2 条（map 图 / meta 元信息）")
	} else {
		logger.Warn("校区底图未装配：需要对象存储与地图仓储；楼栋查询不受影响",
			"object_store_configured", objectStore != nil,
			"map_repo_configured", repos.Maps != nil)
	}

	// ── 第三方密钥池（高德）─────────────────────────────────────
	//
	// 客户端不存死 key：APK 里的字符串一定能被提取，「硬编码 key」等于公开 key。
	// 池化后可以轮换、可以按平台分发、失效时禁用即可而不必发版。
	//
	// **边界必须说清**：key 一旦下发到客户端就不再是秘密。这个池降低的是
	// 「永久硬编码」的风险并让轮换可行，**不能**防止拿到 key 的人滥用；
	// 真正的配额防线在高德控制台（绑包名/签名 + 设配额）。
	//
	// Cipher 复用 TICKET_KEY 派生的同一套 AES（用不同后缀隔离用途），
	// 与身份证号加密的做法一致（ADR-0002：敏感数据必须加密落库）。
	amapKeySvc := apikey.New(apikey.Options{
		Repo:   repos.AMapKeys,
		Cipher: platform.NewAESCipher(cfg.TicketKey + ":amapkey"),
		Clock:  clock,
	})
	// 取用端点**要求会话**：否则任何人都能无限取 key，「不硬编码」就退回成
	// 「公开分发」。这里单独建一个需要会话的路由组（ScopeApp），
	// 与 /admin 的 ScopeAdmin 组区分开。
	if cfg.AuthKey != "" && id.store != nil {
		sessionGroup := engine.Group("/",
			server.RevocableAuthMiddleware(httpStack.tokenV,
				server.NewSessionStoreResolver(id.store, id.store, clock),
				server.ScopeApp),
		)
		apikey.RegisterPublic(sessionGroup, amapKeySvc)
		// 天气查询同样要求会话：挂在同一个 sessionGroup 上。
		weather.RegisterSession(sessionGroup, weatherSvc)

		// ── 发布产物下载（publish/ 前缀，只读）──────────────────────
		//
		// 取对象存储里 publish/ 前缀下的文件（如 publish/app-release.json）。
		// 需要有效会话；前缀在 publish 包内写死，客户端读不到桶内其他目录。
		if objectStore != nil {
			publishSvc := publish.New(publish.Options{Store: objectStore})
			publish.Register(sessionGroup, publishSvc)
			logger.Info("发布产物下载已装配：GET /files/publish/{path}（需会话，仅 publish/ 前缀）")
		} else {
			logger.Warn("发布产物下载未挂载：对象存储未配置")
		}

		logger.Info("高德密钥池已装配：取用端点需会话；天气查询已挂载")
	} else {
		logger.Warn("高德密钥池取用端点未挂载：需要 AUTH_KEY 与身份域才能要求会话")
	}

	// ── 站内消息域 + 通知派生编排 ────────────────────────────────
	//
	// 三处依赖都必须注入，缺一不可：
	//   - UserExists：收件人存在性（内部信 fail-closed 的前提）；不注入则所有内部信
	//     都会被拒成「收件人不存在」——这是刻意的 fail-closed，不是 bug。
	//   - Limiter：内部信按发送者限频；复用既有 RateLimiter，口径与其它端点一致。
	//   - notify.Sink：把 message.Emit 投影给编排层，两域互不 import。
	//
	// 消息端点一律要求会话，因此只在 AuthKey 非空时挂；否则挂上去也是无人可调。
	if cfg.AuthKey != "" {
		var userExists message.UserExistsFunc
		if id.store != nil {
			userExists = messageUserExists(id.store)
		} else {
			logger.Warn("消息域收件人存在性未启用：未配置 DATABASE_URL，内部信将一律被拒")
		}
		msgSvc := message.New(message.Options{
			Repo:       repos.Messages,
			Clock:      clock,
			UserExists: userExists,
			Limiter:    messageLimiter(httpStack.limiter),
		})
		message.Register(engine, msgSvc, currentUserIDOf)

		// 通知派生编排：异步旁路，队列满/写入失败只记 dropped，绝不拖垮主业务。
		d.notifier = notify.New(notify.Options{
			Sink:     notifySink{svc: msgSvc},
			Capacity: 1024,
			Audit:    notifyAudit(auditStore, clock),
			Logger:   logger,
		})
		// 把两个源域的窄钩子接到编排层（跨域编排只在装配层发生）。
		postSvc.SetNotifyHook(postNotifyAdapter{posts: postSvc, notify: d.notifier}.Handle)
		announcementSvc.SetPublishHook(announcementNotifyAdapter{notify: d.notifier}.Handle)
		logger.Info("消息域已装配：端点 /messages* + 通知派生编排（已接帖子 4 触发点 / 公告发布）")
	} else {
		logger.Warn("消息域端点未挂载：需要 AUTH_KEY 才能要求会话")
	}

	// ── 好友与实时聊天域 ──────────────────────────────────────────
	//
	// 把帖子域的词库缓存一并传进去：聊天与帖子共用同一份词库
	// （管理端加词后两边同时生效），但接口由 social_wiring 的适配器转换。
	var chatModeration postModeration
	if moderationWordCache != nil {
		chatModeration = postModeration{inner: moderationWordCache}
	}
	if err := assembleSocial(cfg, engine, id, repos, &d, httpStack, clock, objectStore, logger, chatModeration, postSvc); err != nil {
		return d, err
	}
	assembleMetaverse(cfg, engine, pgPool, &d, clock, objectStore, logger, chatModeration)

	// ── 管理端路由组 ──────────────────────────────────────────────
	//
	// 仅当身份域可用时才挂（否则 admin 会话无从校验）。
	if id.store != nil && cfg.AuthKey != "" {
		adminGroup := engine.Group("/",
			server.RevocableAuthMiddleware(httpStack.tokenV,
				server.NewSessionStoreResolver(id.store, id.store, clock),
				server.ScopeAdmin),
			server.AdminOnly(platform.RoleAdmin),
		)
		announcement.RegisterAdmin(adminGroup, announcementSvc, announcementUserIDOf)
		post.RegisterAdmin(adminGroup, postSvc)
		// 内容流的管理端核对：随机抽样 + 人工确认。
		//
		// 必须在 adminGroup 下——它的路径是 /admin/feed/review，
		// 而 review.go 的注释明确写了「调用方必须挂在管理端鉴权下」。
		// 曾经误挂到普通 engine 上，导致任意学生 App 会话能读待核对样本
		// （含联系方式明文）并伪造「已核实」结论。
		if feedReviewSvc != nil {
			feed.RegisterReview(adminGroup, feedReviewSvc)
		}
		// 内容流管理端列表 / 下架 / 恢复（GET/DELETE/POST /admin/feed/items*）。
		//
		// 与 review 的分工：review 是「抽样核对」，这里是「全量管理」。
		// 同样必须在 adminGroup 下——列表含联系方式明文、删除会改全局可见内容。
		if feedSvc != nil {
			feed.RegisterAdmin(adminGroup, feedSvc)
		}
		// 敏感词库管理：增删改后立即让前缀树失效，新词马上生效。
		if moderationWordsRepo != nil {
			post.RegisterModerationWords(adminGroup, moderationWordsRepo, moderationWordCache, auditStore, logger)
		}
		activity.RegisterAdmin(adminGroup, activitySvc, currentUserIDOf)
		// 消息管理端：跨用户查看 + 管理员发通知。与用户端 /messages* 分开挂，
		// 因为用户端「只返回本人」是硬约束，管理端则要走独立的 AdminList 方法。
		// 这里用同一 Repo 新建一个 Service：msgSvc 定义在上面的 AuthKey 条件块内，
		// 而管理端还需要身份域才算有门槛，两者条件不同。
		adminMsgSvc := message.New(message.Options{
			Repo:  repos.Messages,
			Clock: clock,
		})
		message.RegisterAdmin(adminGroup, adminMsgSvc)
		track.RegisterAdmin(adminGroup, trackSvc)
		classroom.RegisterAdmin(adminGroup, classroomSvc)
		// 校区底图的管理端（上传图 / 列出 / 写换算参数）。
		// 与楼栋管理同一套 admin 会话 + role 门槛：换底图会改变所有点位的
		// 像素含义，影响面比单条楼栋记录大得多，门槛不宜更低。
		if objectStore != nil && repos.Maps != nil {
			classroom.RegisterMapAdmin(adminGroup, classroomSvc)
		}
		apikey.RegisterAdmin(adminGroup, amapKeySvc)
		// 教务公共服务取数账号 + 公共缓存失效（仅管理员）。
		jiaowu.RegisterFetchAccountAdmin(adminGroup, fetchAccountAdmin, jiaowuSvc)
		jiaowu.RegisterCatalogAdmin(adminGroup, jiaowuSvc)
		// 二课公共缓存清理（仅管理员）：公共类是全校共享键，
		// 普通端点拒绝失效，管理员主动清一次（改上游/换 schema 后立即生效）。
		if secondclassSvc != nil {
			secondclass.RegisterAdmin(adminGroup, secondclassSvc)
		}
		// 皮肤包 B 端上传 / 列表 / 激活（issue #53）。与管理台同一套
		// admin 会话 + role 门槛；CreatedBy 取已认证会话的用户 ID 字符串。
		skin.RegisterAdmin(adminGroup, skinSvc, func(c *gin.Context) (string, bool) {
			uid := c.GetString(server.CtxUserID)
			return uid, uid != "" && uid != "0"
		})
		// 应用发布：安装包上传登记（Spec #80）。与皮肤包同一套 admin 会话 +
		// role 门槛；宁高不低——发布安装包是比发布皮肤更高影响的动作。
		release.RegisterAdmin(adminGroup, releaseSvc, func(c *gin.Context) (string, bool) {
			uid := c.GetString(server.CtxUserID)
			return uid, uid != "" && uid != "0"
		})
		// 关于农屿：历史 / 荣誉 / 人员 / 条款的写入（管理端）。
		// 与发布域同一套 admin 会话 + role 门槛：这些内容会直接出现在
		// 「关于」页对全体用户展示，改错一行就是公开的信息错误。
		about.RegisterAdmin(adminGroup, aboutSvc)
		// 校内网站清单：管理端 CRUD（会直接出现在客户端「校内网站」页）。
		sites.RegisterAdmin(adminGroup, sitesSvc)
		// 引导配置：管理端写配置（PUT /guides/:key）。
		// 与「关于」域同一套 admin 会话 + role 门槛：引导内容直接面向全体用户展示。
		guides.RegisterAdmin(adminGroup, guidesSvc)
		// 按学号读画像：与 /admin/* 同一套门槛（admin 会话 + role>=1）。
		if id.userSvc != nil {
			identityuser.RegisterAdmin(adminGroup, id.userSvc, id.store)
		}
		// 群管理端（2026-12-15）：列表 / 详情 / 强制开关群搜索。
		// chatSvc 由 assembleSocial 构造并挂到 d 上；未启用社交域时（无 AUTH_KEY）
		// 为 nil，此时跳过（没有会话就无从校验 admin，组本身也不会建）。
		if d.chatSvc != nil {
			chat.RegisterAdmin(adminGroup, d.chatSvc)
			logger.Info("管理端群管理已装配：GET/PATCH /admin/groups*")
		}
		if d.metaverseSvc != nil {
			metaverse.RegisterAdmin(adminGroup, d.metaverseSvc, currentUserIDOf)
			logger.Info("管理端元宇宙已装配：/admin/metaverse/*")
		}

		// ── 管理端用户管理 ────────────────────────────────────────
		//
		// 列表 / 改角色 / 启停。这是「管理用户」本身的能力，
		// 与上面「按学号读画像」分开注册：那个是只读查看，这里是会改权限与状态的写操作。
		//
		// 提权上限（只有 superuser 能授予 admin）由 user.UserAdminService 内部判定，
		// 这里只负责把「当前操作者」从会话上下文取出来传进去——绝不从请求体取，
		// 否则任何 admin 都能冒充 superuser。
		if id.userSvc != nil {
			userAdminSvc := identityuser.NewUserAdminService(id.store, id.store, id.store)
			// 注入身份证解密能力与敏感访问审计：
			// 超管查用户详情时会解密完整身份证号（配合警方等合规场景），
			// 每次解密都记一条 admin_view_pii，否则事后无法追溯谁看过谁的身份证。
			// 密钥派生与 login 子域一致（同一 TicketKey + ":idcard" 后缀）。
			userAdminSvc.WithPII(
				platform.NewAESCipher(cfg.TicketKey+":idcard"),
				func(action, target string) {
					if auditStore == nil {
						return
					}
					_ = auditStore.Append(context.Background(), mail.AuditEntry{
						RequestID: "admin-pii", Action: action, Target: target,
						Result: "ok", OccurredAt: clock.Now(),
					})
				},
			)
			// 学籍档案读取：让 /admin/users/:id 能一并返回学校同步的完整档案。
			// 解密密钥与 ProfileOf 用的同一派生（TicketKey + ":idcard"），
			// store 层只碰密文，明文只在装配层的桥里出现。
			userAdminSvc.WithStudentProfileReader(
				bridge.NewStudentProfile(id.store, platform.NewAESCipher(cfg.TicketKey+":idcard")),
			)
			identityuser.RegisterUserAdmin(adminGroup, userAdminSvc)
			logger.Info("管理端用户管理已装配：4 条（列表/详情/改角色/启停），超管可查完整档案（含身份证，已记审计）")
		}

		// ── 运维只读端点 ──────────────────────────────────────────
		//
		// 审计流水查询与分组统计。审计写是旁路（异步批量），读走同一个池、
		// 不过缓冲——看到的是「已落库的部分」，这是刻意的：查询绝不能因等写而阻塞。
		auditQuerier := ops.AuditQuerier{}
		if pgAudit != nil {
			auditQuerier.Query = func(ctx context.Context, q mail.AuditQuery) ([]mail.AuditRecord, error) {
				return mail.QueryAudit(ctx, pgAudit.Pool(), q)
			}
			auditQuerier.Stats = func(ctx context.Context, since time.Time) ([]mail.AuditStat, error) {
				return mail.QueryAuditStats(ctx, pgAudit.Pool(), since)
			}
		}
		ops.Register(adminGroup, auditQuerier)

		// ── 运行时可变配置 ────────────────────────────────────────
		//
		// 只覆盖少数「改错不会造成安全事故」的项（见 rtconfig.Defs 的白名单）。
		// 密钥、连接串、出站白名单等一律**不进**这里——那些只能改 .env 再重启，
		// 给它们一个「点一下立即生效」的按钮只会放大风险面。
		var rtRepo rtconfig.Repo
		if pgPool != nil {
			rtRepo = rtstore.NewPGRepo(pgPool)
		} else {
			rtRepo = rtstore.NewMemoryRepo()
			logger.Warn("运行时配置使用内存实现：重启即丢失，生产应配 DATABASE_URL")
		}
		rtCfg := rtconfig.New(rtRepo, map[string]json.RawMessage{
			// 环境变量值是「默认值」：库里没有覆盖时用它。
			rtconfig.KeyRateLimitPerMinute: jsonValue(cfg.RateLimitPerMinute),
			rtconfig.KeyWeatherRefreshMin:  jsonValue(cfg.WeatherRefreshMin),
			rtconfig.KeyWeatherCacheTTLMin: jsonValue(cfg.WeatherCacheTTLMin),
			rtconfig.KeySemesterEndDates:   jsonValue(cfg.SemesterEndDates),
		})
		// 限流阈值热生效：改完立刻作用到下一个请求。
		if httpStack.limiter != nil {
			rtCfg.OnChange(rtconfig.KeyRateLimitPerMinute, func(raw json.RawMessage) {
				var n int
				if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
					httpStack.limiter.SetLimit(n)
					logger.Info("限流阈值已热更新", "limit", n)
				}
			})
		}
		// 启动时把库里的覆盖值加载进来（否则第一次请求前仍是 env 值）。
		if err := rtCfg.Load(context.Background()); err != nil {
			logger.Warn("加载运行时配置失败，将使用环境变量默认值", "err", err)
		}
		ops.RegisterRuntimeConfig(adminGroup, rtCfg)
		logger.Info("运行时配置已装配：可热改项见 /admin/ops/runtime-config")

		// ── 容器运维（docker.sock）──────────────────────────────
		//
		// 只有 server 容器挂了 /var/run/docker.sock 时才挂这些端点；
		// 没挂就不注册（404），绝不让管理端误以为能管容器。
		// docker.sock 等价于宿主机 root，所以 Client 内部有固定容器白名单，
		// 且唯一写操作是重启 server 自己。
		dockerClient := dockerops.New("")
		if dockerClient.Available(context.Background()) {
			dockerops.Register(adminGroup, dockerClient, func(ctx context.Context, action, result string) {
				if auditStore != nil {
					_ = auditStore.Append(ctx, mail.AuditEntry{
						RequestID: "docker-ops", Action: action, Result: result,
						OccurredAt: clock.Now(),
					})
				}
			})
			logger.Info("容器运维端点已装配：状态/日志/重启 server")
		} else {
			logger.Warn("容器运维端点未挂载：未检测到 docker.sock（server 容器需挂载 /var/run/docker.sock）")
		}

		// 配置查看（已脱敏）。只读是刻意的：本仓配置全部来自环境变量，
		// 改任何一项都要重启进程，在线写配置只会制造「看起来改了其实没改」的故障。
		// 运维要改配置请改 .env 后重建容器。
		ops.RegisterConfig(adminGroup, func() ops.ConfigView {
			return ops.ConfigView{
				AppEnv:             cfg.AppEnv,
				Addr:               cfg.Addr,
				AuthEnabled:        cfg.AuthKey != "",
				AppSignEnabled:     len(cfg.AppSigningKeys) > 0,
				TicketKeySet:       cfg.TicketKey != "",
				TicketKeyLen:       len(cfg.TicketKey),
				HTTPEnforce:        cfg.HTTPEnforce,
				OutboundDoer:       infra.outboundDoer,
				HTTPAllowlist:      cfg.HTTPAllowlist,
				HTTPTimeoutSec:     cfg.HTTPTimeoutSec,
				AccelEnabled:       cfg.AccelEnabled,
				DatabaseConfigured: cfg.DatabaseURL != "",
				RedisConfigured:    cfg.RedisAddr != "",
				RedisAddr:          cfg.RedisAddr,
				RedisDBNum:         cfg.RedisDB,
				MinIOConfigured:    cfg.MinIOEndpoint != "",
				MinIOEndpoint:      cfg.MinIOEndpoint,
				MinIOBucket:        cfg.MinIOBucket,
				StoreMode:          string(repos.Mode),
				SMTPSet:            cfg.SMTPHost != "",
				RateLimitPerMinute: cfg.RateLimitPerMinute,
				ShutdownTimeoutSec: cfg.ShutdownTimeoutSec,
				TrustedProxyCount:  countTrustedProxies(cfg.TrustedProxies),
			}
		})
		logger.Info("运维端点已装配：审计 2 条 + 配置查看 1 条")
	} else {
		logger.Warn("管理端端点未挂载：需要身份域（DATABASE_URL）与 AuthKey 才能校验 admin 会话")
	}

	// ── 观测出口 /status ──────────────────────────────────────────
	//
	// #24 / Spec M6：观测出口 /status。与 /healthz 分开——后者只报进程存活、不探下游。
	// 探针用真实依赖的 Ping，Redis 掉线后本端点会如实报 down。
	var pgPing, redisPing func(context.Context) error
	if pgAudit != nil {
		pgPing = pgAudit.Ping
	} else if id.store != nil {
		pgPing = id.store.Ping
	}
	if infra.cache != nil {
		redisPing = infra.cache.Ping
	} else if rt, ok := infra.tickets.(*platform.RedisTicketStore); ok {
		redisPing = rt.Ping
	}
	breakerName := "none"
	if infra.cache != nil {
		breakerName = fmt.Sprint(infra.cache.BreakerState())
	}
	// storage 必须如实反映业务仓储实际用的实现，不能只看 DATABASE_URL：
	// 配了库但走内存（或反之）时，运维看 /status 会被误导。
	storageKind := string(repos.Mode)
	// 埋点缓冲计数接进 /status：dropped 是「缓冲满就丢」的静默行为的唯一观测面。
	httpserver.RegisterStatus(engine, httpserver.NewStatusProbe(pgPing, redisPing, func() string {
		if infra.cache != nil {
			return fmt.Sprint(infra.cache.BreakerState())
		}
		return breakerName
	}, storageKind, func() (int64, int64) {
		if trackSvc == nil {
			return 0, 0
		}
		return trackSvc.Written(), trackSvc.Dropped()
	}, func() int64 {
		if postSvc == nil {
			return 0
		}
		return postSvc.CleanupFailureCount()
	}, objectStoreKind))

	return d, nil
}

// countTrustedProxies 统计可信代理条目数（只报数量，不报具体地址）。
//
// 为什么只报数量：具体代理地址属于网络拓扑信息，管理台泄露它会告诉攻击者
// 「从哪伪造 X-Forwarded-For 才被采信」。数量足够判断「有没有配」。
func countTrustedProxies(raw string) int {
	n := 0
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) != "" {
			n++
		}
	}
	return n
}

// jsonValue 把任意值编码成 JSON（用于构造运行时配置的环境变量默认值）。
func jsonValue(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(b)
}

// tasksTicketAdapter 把 jiaowu 的取票能力适配成 tasks.TicketProvider。
//
// 为什么需要它：两个子域互不 import（架构约束），但 tasks 的配方下发
// 确实需要网关票。适配器放在装配层，让它成为唯一的耦合点——
// 将来换票源只改这里。
//
// userID 类型不一致（tasks 用 int64、jiaowu 用 string），转换在这里做。
type tasksTicketAdapter struct {
	jiaowu *jiaowu.Service
	logger *slog.Logger
}

// GatewayTicket 实现 tasks.TicketProvider。
//
// 把 jiaowu 的各种票错误统一映射为 tasks.ErrNoTicket：
// 对 tasks 来说只有两种状态——有票 / 没票（无论 missing 还是 expired，
// 客户端动作都一样：引导用户重新登录 WebVPN）。
func (a tasksTicketAdapter) GatewayTicket(ctx context.Context, userID int64) (string, error) {
	if a.jiaowu == nil {
		return "", tasks.ErrNoTicket
	}
	ticket, err := a.jiaowu.GatewayTicket(ctx, strconv.FormatInt(userID, 10))
	if err != nil {
		// 不把内部错误写进日志：票相关错误文本可能含凭据前缀。
		if a.logger != nil {
			a.logger.Info("任务板取网关票失败", "userID", userID,
				"reason", "票不可用或已过期")
		}
		return "", tasks.ErrNoTicket
	}
	if strings.TrimSpace(ticket) == "" {
		return "", tasks.ErrNoTicket
	}
	return ticket, nil
}
