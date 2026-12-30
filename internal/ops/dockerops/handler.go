package dockerops

// 容器运维的 HTTP 层。
//
// 全部挂在 adminGroup（ScopeAdmin + AdminOnly）。写操作（重启）额外记审计，
// 且只允许 server 容器——这是本包唯一会改变宿主机状态的端点。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// AuditFunc 是审计回调（由装配层注入；可为 nil）。
// 只回动作与结果，不回任何凭据或宿主机路径。
type AuditFunc func(ctx context.Context, action, result string)

// Register 挂载容器运维端点。
//
//	GET  /admin/ops/containers            本 compose 容器状态
//	GET  /admin/ops/containers/:name/logs 容器尾部日志（白名单限制）
//	GET  /admin/ops/logs                  统一日志查询（跨容器过滤，只读）
//	POST /admin/ops/containers/server/restart  重启 server（唯一写操作）
func Register(r gin.IRouter, client *Client, audit AuditFunc) {
	if client == nil {
		return // 未挂 docker.sock：不注册，端点 404
	}
	r.GET("/admin/ops/containers", listHandler(client))
	r.GET("/admin/ops/containers/:name/logs", logsHandler(client))
	r.GET("/admin/ops/logs", unifiedLogsHandler(client))
	r.POST("/admin/ops/containers/server/restart", restartHandler(client, audit))
}

func listHandler(c *Client) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		items, err := c.List(ctx.Request.Context())
		if err != nil {
			apperr.WriteGin(ctx, err)
			return
		}
		ctx.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func logsHandler(c *Client) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		name := ctx.Param("name")
		// 白名单校验在 Client.Logs 里再做一次（纵深防御，不只靠路由形态）。
		if !IsManaged(name) {
			apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeNotFound, "容器不在管理范围内"))
			return
		}
		tail := 0
		if raw := ctx.Query("tail"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v <= 0 {
				apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeValidationFailed, "tail 不合法"))
				return
			}
			tail = v
		}
		text, err := c.Logs(ctx.Request.Context(), name, tail)
		if err != nil {
			apperr.WriteGin(ctx, err)
			return
		}
		ctx.JSON(http.StatusOK, gin.H{"name": name, "logs": text})
	}
}

// unifiedLogsHandler 是统一日志查询入口。
//
//	GET /admin/ops/logs?container=nongyu-server&tail=200&limit=200&since=...&until=...&keyword=...&level=...
//
// container 可省略（查全部白名单容器）或传白名单内的容器名；只回日志行与来源容器名，
// 绝不回显宿主机路径 / 非白名单容器名。
func unifiedLogsHandler(c *Client) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		q := LogQuery{Keyword: ctx.Query("keyword"), Level: ctx.Query("level")}
		if raw := ctx.Query("container"); raw != "" {
			for _, name := range strings.Split(raw, ",") {
				name = strings.TrimSpace(name)
				if !IsManaged(name) {
					apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeNotFound, "容器不在管理范围内"))
					return
				}
				q.Containers = append(q.Containers, name)
			}
		}
		for _, field := range []struct {
			key string
			dst *int
		}{
			{"tail", &q.Tail}, {"limit", &q.Limit},
		} {
			if raw := ctx.Query(field.key); raw != "" {
				v, err := strconv.Atoi(raw)
				if err != nil || v <= 0 || v > 1000 {
					apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeValidationFailed, "%s 不合法（1..1000）", field.key))
					return
				}
				*field.dst = v
			}
		}
		for _, field := range []struct {
			key string
			dst *time.Time
		}{
			{"since", &q.Since}, {"until", &q.Until},
		} {
			if raw := ctx.Query(field.key); raw != "" {
				t, err := time.Parse(time.RFC3339, raw)
				if err != nil {
					apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeValidationFailed, "%s 需为 RFC3339 时间", field.key))
					return
				}
				*field.dst = t
			}
		}
		items, truncated, err := c.LogsQuery(ctx.Request.Context(), q)
		if err != nil {
			apperr.WriteGin(ctx, err)
			return
		}
		ctx.JSON(http.StatusOK, gin.H{"items": items, "truncated": truncated})
	}
}

func restartHandler(c *Client, audit AuditFunc) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		wait := 5
		if raw := ctx.Query("t"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v <= 0 {
				apperr.WriteGin(ctx, apperr.Errorf(apperr.CodeValidationFailed, "t 不合法"))
				return
			}
			wait = v
		}
		if err := c.RestartServer(ctx.Request.Context(), wait); err != nil {
			if audit != nil {
				audit(ctx.Request.Context(), "container_restart", "failed")
			}
			apperr.WriteGin(ctx, err)
			return
		}
		if audit != nil {
			audit(ctx.Request.Context(), "container_restart", "ok")
		}
		// 重启会中断当前连接：响应可能发不出去，这是预期行为。
		ctx.JSON(http.StatusOK, gin.H{"ok": true, "container": string(ContainerServer)})
	}
}
