package feed

// 画像相关的 HTTP 端点。
//
//	GET  /feed/affinity                 取自己的偏好（按 Score 降序）
//	POST /feed/affinity/recompute       重算（冷启动）
//	POST /feed/affinity/click           记录一次点击（body: {itemId}）
//	POST /feed/affinity/engage          记录一次互动（body: {itemId}）
//
// ## 为什么这些端点需要登录，而 /feed 读取也要
//
// 本仓的公开只读清单 publicReadablePaths 已被刻意清空（2026-11-23），
// 所有业务内容都要求会话。画像更是如此——它是**按人的**数据，
// 不可能公开。

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/school"
)

// affinityView 是偏好的对外视图。
type affinityView struct {
	SourceType string `json:"sourceType"`
	// Score 是排序分（越大越偏好）。客户端不需要自己算权重。
	Score float64 `json:"score"`
	// 三个原始信号，便于客户端展示与排障。
	ClickScore  float64 `json:"clickScore"`
	EngageCount int     `json:"engageCount"`
	MajorMatch  int     `json:"majorMatch"`

	LastClickAt string `json:"lastClickAt,omitempty"`
	ComputedAt  string `json:"computedAt"`
}

func viewOfAffinity(a Affinity) affinityView {
	v := affinityView{
		SourceType:  string(a.SourceType),
		Score:       a.Score(),
		ClickScore:  a.ClickScore,
		EngageCount: a.EngageCount,
		MajorMatch:  a.MajorMatch,
		ComputedAt:  a.ComputedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
	if a.LastClickAt != nil {
		v.LastClickAt = a.LastClickAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	return v
}

// RegisterAffinity 挂载画像路由。需登录。
func RegisterAffinity(r gin.IRouter, svc *Service) {
	r.GET("/feed/affinity", affinityListHandler(svc))
	r.POST("/feed/affinity/recompute", affinityRecomputeHandler(svc))
	r.POST("/feed/affinity/click", affinityClickHandler(svc))
	r.POST("/feed/affinity/engage", affinityEngageHandler(svc))
}

// userIDOf 从上下文取已认证用户。
//
// 只从 school.CtxUserID 取，**不读 body / query 里的 userID**：
// 否则任何人都能查到别人的画像。这与本仓其它域的 fail-closed 口径一致。
func userIDOf(c *gin.Context) (int64, bool) {
	raw, ok := c.Get(school.CtxUserID)
	if !ok {
		return 0, false
	}
	s, ok := raw.(string)
	if !ok || s == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func affinityListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "缺少已认证身份",
			})
			return
		}
		list, err := svc.ListAffinity(c.Request.Context(), uid)
		if err != nil {
			if errors.Is(err, ErrNoAffinityRepo) {
				c.JSON(http.StatusServiceUnavailable, errorResponse{
					Code: "affinity_unavailable", Message: "偏好能力未装配",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "读取偏好失败",
			})
			return
		}
		out := make([]affinityView, 0, len(list))
		for _, a := range list {
			out = append(out, viewOfAffinity(a))
		}
		c.JSON(http.StatusOK, gin.H{"items": out})
	}
}

func affinityRecomputeHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "缺少已认证身份",
			})
			return
		}
		list, err := svc.RecomputeAffinity(c.Request.Context(), uid, 0)
		if err != nil {
			if errors.Is(err, ErrNoAffinityRepo) {
				c.JSON(http.StatusServiceUnavailable, errorResponse{
					Code: "affinity_unavailable", Message: "偏好能力未装配",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "重算偏好失败",
			})
			return
		}
		out := make([]affinityView, 0, len(list))
		for _, a := range list {
			out = append(out, viewOfAffinity(a))
		}
		c.JSON(http.StatusOK, gin.H{"items": out})
	}
}

// itemRef 是「对哪条内容发生了行为」的请求体。
type itemRef struct {
	ItemID int64 `json:"itemId"`
}

func affinityClickHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "缺少已认证身份",
			})
			return
		}
		var ref itemRef
		if err := c.ShouldBindJSON(&ref); err != nil || ref.ItemID <= 0 {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "需要 itemId",
			})
			return
		}
		if err := svc.RecordClick(c.Request.Context(), uid, ref.ItemID); err != nil {
			if errors.Is(err, ErrNotFound) {
				c.JSON(http.StatusNotFound, errorResponse{
					Code: codeNotFound, Message: "内容不存在",
				})
				return
			}
			if errors.Is(err, ErrNoAffinityRepo) {
				c.JSON(http.StatusServiceUnavailable, errorResponse{
					Code: "affinity_unavailable", Message: "偏好能力未装配",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "记录点击失败",
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func affinityEngageHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "缺少已认证身份",
			})
			return
		}
		var ref itemRef
		if err := c.ShouldBindJSON(&ref); err != nil || ref.ItemID <= 0 {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "需要 itemId",
			})
			return
		}
		if err := svc.RecordEngage(c.Request.Context(), uid, ref.ItemID); err != nil {
			if errors.Is(err, ErrNotFound) {
				c.JSON(http.StatusNotFound, errorResponse{
					Code: codeNotFound, Message: "内容不存在",
				})
				return
			}
			if errors.Is(err, ErrNoAffinityRepo) {
				c.JSON(http.StatusServiceUnavailable, errorResponse{
					Code: "affinity_unavailable", Message: "偏好能力未装配",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "记录互动失败",
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}
