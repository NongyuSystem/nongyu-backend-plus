// Package ops 是**运维管理**业务域：只读的诊断与查询能力。
//
// 它与各业务域的管理端（/admin/posts 等）的区别：
//   - 这里不碰业务数据，只看系统的「运行痕迹」（审计流水、缓存、依赖健康）；
//   - 全部挂在 adminGroup，需要 admin 会话 + RoleAdmin；
//   - **只读**：运维端点的价值在于「看清发生了什么」，任何会改状态的动作
//     都属于对应业务域（例如清缓存由各域自己提供），不在这里统一做。
//
// 为什么单独成域：这些查询跨多个底层设施（audit_log 表、Redis、各域计数器），
// 放进任何单一业务域都会让那个域反向依赖别的域的表。
package ops

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform/mail"
)

// BasePath 是运维端点的前缀。
const BasePath = "/admin/ops"

// AuditQuerier 是审计查询的能力接缝（由装配层注入真实 PG 实现）。
//
// 用函数类型而不是接口：装配层只需要把两个现成的包级函数塞进来，
// 定义一个接口反而多一层无意义的间接。
type AuditQuerier struct {
	Query func(ctx context.Context, q mail.AuditQuery) ([]mail.AuditRecord, error)
	Stats func(ctx context.Context, since time.Time) ([]mail.AuditStat, error)
}

// Register 挂载运维只读端点。
//
//	GET /admin/ops/audit        审计明细（分页 / 按用户/动作/结果/时间筛）
//	GET /admin/ops/audit/stats  审计分组统计（默认最近 24 小时）
func Register(r gin.IRouter, q AuditQuerier) {
	r.GET(BasePath+"/audit", auditListHandler(q))
	r.GET(BasePath+"/audit/stats", auditStatsHandler(q))
}

// auditView 是审计明细的对外形状。
type auditView struct {
	ID         int64  `json:"id"`
	RequestID  string `json:"requestId"`
	UserID     string `json:"userId"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	Result     string `json:"result"`
	OccurredAt string `json:"occurredAt"`
}

func auditListHandler(q AuditQuerier) gin.HandlerFunc {
	return func(c *gin.Context) {
		if q.Query == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "审计查询未配置（需要 DATABASE_URL）"))
			return
		}
		query := mail.AuditQuery{
			UserID: c.Query("userId"),
			Action: c.Query("action"),
			Result: c.Query("result"),
		}
		if raw := c.Query("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v <= 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "limit 不合法"))
				return
			}
			query.Limit = v
		}
		if raw := c.Query("afterId"); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < 0 {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "afterId 不合法"))
				return
			}
			query.AfterID = v
		}
		if raw := c.Query("since"); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "since 需为 RFC3339 时间"))
				return
			}
			query.Since = t
		}
		if raw := c.Query("until"); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "until 需为 RFC3339 时间"))
				return
			}
			query.Until = t
		}

		rows, err := q.Query(c.Request.Context(), query)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		items := make([]auditView, 0, len(rows))
		var next int64
		for _, r := range rows {
			items = append(items, auditView{
				ID: r.ID, RequestID: r.RequestID, UserID: r.UserID,
				Action: r.Action, Target: r.Target, Result: r.Result,
				OccurredAt: r.OccurredAt.UTC().Format(time.RFC3339),
			})
			next = r.ID // 最后一条是最旧的，作为下一页游标
		}
		out := gin.H{"items": items}
		// 只有取满一页才给游标：不满说明已经到底，给游标会让客户端多跑一次空查询。
		if len(items) >= queryOr(query.Limit, 100) {
			out["nextAfterId"] = next
		}
		c.JSON(http.StatusOK, out)
	}
}

func auditStatsHandler(q AuditQuerier) gin.HandlerFunc {
	return func(c *gin.Context) {
		if q.Stats == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "审计统计未配置（需要 DATABASE_URL）"))
			return
		}
		since := time.Now().Add(-24 * time.Hour)
		if raw := c.Query("since"); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "since 需为 RFC3339 时间"))
				return
			}
			since = t
		}
		stats, err := q.Stats(c.Request.Context(), since)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"since": since.UTC().Format(time.RFC3339), "items": stats})
	}
}

func queryOr(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
