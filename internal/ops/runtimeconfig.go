package ops

// 运行时配置的读写端点。
//
//   GET    /admin/ops/runtime-config          列出可热改项及当前值
//   PUT    /admin/ops/runtime-config/:key     修改一项
//   DELETE /admin/ops/runtime-config/:key     恢复默认（删除覆盖）
//
// 与 /admin/ops/config（只读、全量、脱敏）的区别：
//   - 那个看的是**环境变量**层面的配置，改了要重启；
//   - 这里是**可热改的少数几项**，改完立即生效。
//
// 写入白名单在 rtconfig.Defs 里：不在其中的 key 一律拒绝，
// 防止运维手写任意 key 进库（读取方只会忽略，等于静默无效）。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/ops/rtconfig"
	"nongyu-backend-plus/internal/server"
)

// RegisterRuntimeConfig 挂载运行时配置的读写端点。
func RegisterRuntimeConfig(r gin.IRouter, svc *rtconfig.Service) {
	if svc == nil {
		return
	}
	r.GET(BasePath+"/runtime-config", listRuntimeConfigHandler(svc))
	r.PUT(BasePath+"/runtime-config/:key", setRuntimeConfigHandler(svc))
	r.DELETE(BasePath+"/runtime-config/:key", resetRuntimeConfigHandler(svc))
}

func listRuntimeConfigHandler(svc *rtconfig.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		items, err := svc.Items(c.Request.Context())
		if err != nil {
			apperr.WriteGin(c, fmt.Errorf("读取运行时配置失败：%w", err))
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func setRuntimeConfigHandler(svc *rtconfig.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := strings.TrimSpace(c.Param("key"))
		// 只收原始 JSON：值的类型由 rtconfig.Defs 里的 Validate 决定，
		// 用强类型 struct 接会逼所有配置项共用一个类型。
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<10))
		if err != nil || len(raw) == 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体为空"))
			return
		}
		if !json.Valid(raw) {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体不是合法 JSON"))
			return
		}
		// 操作者只从会话取：写配置必须能追溯到人。
		operator := "unknown"
		if uid, ok := server.CurrentUserID(c); ok {
			operator = formatInt64(uid)
		}
		if err := svc.Set(c.Request.Context(), key, json.RawMessage(raw), operator); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "%v", err))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "key": key, "value": json.RawMessage(raw)})
	}
}

func resetRuntimeConfigHandler(svc *rtconfig.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := strings.TrimSpace(c.Param("key"))
		if err := svc.Reset(c.Request.Context(), key); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "%v", err))
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "key": key, "restored": true})
	}
}

// formatInt64 把用户 id 转成写库用的字符串（不引入 strconv 只为这一处）。
func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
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
