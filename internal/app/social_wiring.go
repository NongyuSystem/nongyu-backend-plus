package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/app/notify"
	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/content/friend"
	"nongyu-backend-plus/internal/platform"
	redisx "nongyu-backend-plus/internal/platform/redis"
	"nongyu-backend-plus/internal/server"
)

// 本文件把「好友域 + 实时聊天域 + Redis 跨实例广播总线 + 好友通知派生」接进装配。
//
// 两个业务域互相不知道对方的存在：
//   - chat.Options.CanChat 只收一个 func(ctx, a, b) (bool, error)，由这里把
//     friendSvc.CanInteract 注入；
//   - friendSvc.SetHook 只发 friend.Event，由这里适配成 notify.Event 走异步通知旁路。

// assembleSocial 装配好友域与实时聊天域。
//
// 两者所有端点（包括 GET /chat/ws）都要求有效会话，因此仅在 cfg.AuthKey 非空时挂载
// （与消息域同口径：没有会话鉴权密钥时挂上去也无人可调，且避免开放匿名接口）。
func assembleSocial(
	cfg config.Config,
	engine *gin.Engine,
	id identityDeps,
	repos repoBundle,
	d *domainDeps,
	httpStack *httpStack,
	clock platform.Clock,
	objectStore platform.ObjectStore,
	logger *slog.Logger,
) error {
	if cfg.AuthKey == "" {
		logger.Warn("好友与聊天域端点未挂载：需要 AUTH_KEY 才能要求会话")
		return nil
	}

	// 用户存在性校验（fail-closed：未配置身份库时一律当用户不存在）。
	var friendUserExistsFn friend.UserExistsFunc
	var chatUserExistsFn chat.UserExistsFunc
	if id.store != nil {
		friendUserExistsFn = func(ctx context.Context, userID int64) (bool, error) {
			return userExistsInRepo(ctx, id.store, userID)
		}
		chatUserExistsFn = func(ctx context.Context, userID int64) (bool, error) {
			return userExistsInRepo(ctx, id.store, userID)
		}
	} else {
		logger.Warn("好友/聊天域用户存在性未启用：未配置 DATABASE_URL，加好友将被拒")
	}

	// 1. 好友域
	friendSvc := friend.New(friend.Options{
		Repo:       repos.Friends,
		Clock:      clock,
		UserExists: friendUserExistsFn,
		Limiter:    friendLimiter(httpStack.limiter),
	})
	if d.notifier != nil {
		friendSvc.SetHook(friendNotifyAdapter{notify: d.notifier}.Handle)
	}
	friend.Register(engine, friendSvc, currentUserIDOf)

	// 2. 聊天广播总线（配了 REDIS_ADDR 走 Redis Pub/Sub；未配退化为进程内并显式告警）
	bus, closeBus, err := buildChatBus(cfg, logger)
	if err != nil {
		return err
	}

	hub := chat.NewHub(bus)
	hubCtx, hubCancel := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		if err := hub.Run(hubCtx); err != nil && hubCtx.Err() == nil {
			logger.Error("聊天实时广播订阅异常退出", "err", err)
		}
	}()

	d.chatHub = hub
	d.chatHubCancel = hubCancel
	d.chatHubDone = hubDone
	d.closeChatBus = closeBus

	// 3. 聊天域
	chatSvc := chat.New(chat.Options{
		Repo:        repos.Chat,
		Clock:       clock,
		Limiter:     chatLimiter(httpStack.limiter),
		CanChat:     friendSvc.CanInteract,
		UserExists:  chatUserExistsFn,
		ObjectStore: objectStore,
		Bus:         bus,
	})
	chat.Register(engine, chatSvc, hub, currentUserIDOf)

	logger.Info("好友与实时聊天域已装配：/friends* + /chat* + /chat/ws",
		"bus", busKindLabel(cfg.RedisAddr))
	return nil
}

func busKindLabel(redisAddr string) string {
	if redisAddr != "" {
		return "redis-pubsub"
	}
	return "memory"
}

// buildChatBus 构造聊天事件广播总线。
//
// 配了 REDIS_ADDR 但连不上时返回错误（不静默降级，避免生产多实例悄悄退化成单机内存）。
// 未配 REDIS_ADDR 时退化为进程内 MemoryBus 并显式告警。
func buildChatBus(cfg config.Config, logger *slog.Logger) (chat.Bus, func() error, error) {
	if cfg.RedisAddr == "" {
		logger.Warn("实时聊天广播总线使用进程内实现（MemoryBus）：多实例部署不会跨实例推送，仅限单实例开发/测试")
		return chat.NewMemoryBus(), nil, nil
	}
	bus, err := redisx.NewPubSubBus(redisx.RedisOptions{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
		Prefix:   cfg.RedisPrefix,
	}, "")
	if err != nil {
		return nil, nil, fmt.Errorf("app: 构造聊天 Redis 总线失败：%w", err)
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := bus.Ping(pingCtx); err != nil {
		_ = bus.Close()
		return nil, nil, fmt.Errorf("app: 聊天 Redis 总线不可达：%w", err)
	}
	return bus, bus.Close, nil
}

func userExistsInRepo(ctx context.Context, repo platform.UserRepo, userID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	_, err := repo.ByID(ctx, userID)
	if platform.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func friendLimiter(rl *server.RateLimiter) friend.Limiter {
	if rl == nil {
		return nil
	}
	return rateLimiterAdapter{rl: rl}
}

func chatLimiter(rl *server.RateLimiter) chat.Limiter {
	if rl == nil {
		return nil
	}
	return rateLimiterAdapter{rl: rl}
}

// friendNotifyAdapter 把好友域事件投影成 notify.Event 走异步旁路通知。
type friendNotifyAdapter struct {
	notify *notify.Notifier
}

func (a friendNotifyAdapter) Handle(ev friend.Event) {
	if a.notify == nil {
		return
	}
	switch ev.Kind {
	case friend.EventRequestSent:
		body := ev.Message
		if body == "" {
			body = "请求添加你为好友"
		}
		a.notify.Enqueue(notify.Event{
			RecipientID:    ev.ToUserID,
			ActorID:        ev.FromUserID,
			SourceDomain:   "friend",
			SourceObjectID: fmt.Sprintf("request:%d", ev.RequestID),
			Title:          "收到新的好友申请",
			Body:           body,
		})
	case friend.EventRequestAccepted:
		a.notify.Enqueue(notify.Event{
			RecipientID:    ev.FromUserID,
			ActorID:        ev.ToUserID,
			SourceDomain:   "friend",
			SourceObjectID: fmt.Sprintf("accepted:%d", ev.RequestID),
			Title:          "好友申请已通过",
			Body:           "对方已同意你的好友申请",
		})
	}
}
