package app

import (
	"context"
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/config"
	"nongyu-backend-plus/internal/metaverse"
	"nongyu-backend-plus/internal/platform"
)

// assembleMetaverse 装配「农屿元宇宙（3D 房间与实时同步）」域。
//
// 所有端点（包括 GET /metaverse/ws）都要求有效会话，仅在 cfg.AuthKey 非空时挂载
// （与好友/聊天域同口径）。
// 好友权限与敏感词审核通过函数注入，metaverse 包不 import 其他业务域。
func assembleMetaverse(
	cfg config.Config,
	engine *gin.Engine,
	pgPool *pgxpool.Pool,
	d *domainDeps,
	clock platform.Clock,
	objectStore platform.ObjectStore,
	logger *slog.Logger,
	moderation postModeration,
) {
	if cfg.AuthKey == "" {
		logger.Warn("元宇宙域端点未挂载：需要 AUTH_KEY 才能要求会话")
		return
	}

	var repo metaverse.Repo
	if pgPool != nil {
		repo = metaverse.NewPGRepo(pgPool)
	} else {
		repo = metaverse.NewMemoryRepo(clock.Now)
		logger.Warn("元宇宙域使用内存存储回落：未配置 DATABASE_URL")
	}

	var checkText metaverse.CheckTextFunc
	if moderation.inner != nil {
		checkText = func(_ context.Context, text string) (bool, string) {
			res := moderation.Check(text)
			return res.Hit, res.Word
		}
	}

	svc := metaverse.New(metaverse.Options{
		Repo:           repo,
		ObjectStore:    objectStore,
		Clock:          clock,
		CanVisitFriend: d.metaverseCanVisit,
		CheckText:      checkText,
	})
	d.metaverseSvc = svc
	metaverse.Register(engine, svc, currentUserIDOf)
	logger.Info("元宇宙域已装配：/metaverse/* 与 GET /metaverse/ws")
}
