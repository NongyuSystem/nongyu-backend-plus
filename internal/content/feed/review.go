package feed

// 管理员抽样核对。
//
// ## 为什么需要人工核对
//
// 回灌内容来自客户端，后端零出站、无法核实真伪。「只新增不覆盖」挡住的是
// 「改写已有条目」，挡不住「首次提交一条完全伪造的活动」——
// 比如编一个 upstream id，标题写「免费领二课分」，群号填自己的。
//
// 唯一能判定真伪的是**人对上游**（i川农 App / 网页）看一眼。
// 所以这套端点只做三件事：抽出来、给人看、记下人的判断。
//
// ## 为什么是随机抽而不是全量排队
//
// 全量排队会让管理员面对几千条待核项，最后一条也不看。
// 随机抽 + 冲突优先的组合能让他每次打开都看到「最值得看的几条」：
//
//  1. 先看 conflict_count > 0 的（被多人重复提交 = 有争议）
//  2. 再随机抽 pending 的（无人重复提交不代表没问题，只是没人撞上）
//
// ## 为什么后端不出站
//
// 既有决策：二课后端零出站、零凭据。所以核对不可能是「后端自动比对上游」，
// 只能把内容摆出来给管理员，由他去 App 里看。这是设计约束，不是缺陷。

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

// ReviewCandidate 是一条待核对的内容（管理端视图）。
type ReviewCandidate struct {
	ID        int64  `json:"id"`
	SourceID  int64  `json:"sourceId"`
	Title     string `json:"title"`
	Summary   string `json:"summary"`
	FeedAt    string `json:"feedAt"`
	Addr      string `json:"addr,omitempty"`
	TypeName  string `json:"typeName,omitempty"`
	GroupName string `json:"groupName,omitempty"`
	// 溯源：谁提交的、累计冲突几次。
	FirstSubmittedBy int64  `json:"firstSubmittedBy,omitempty"`
	ConflictCount    int    `json:"conflictCount"`
	ReviewStatus     string `json:"reviewStatus"`
	// 参与方式与联系人原文：管理员核对时最需要看的就是这几个。
	GroupNos     []string `json:"groupNos,omitempty"`
	QQs          []string `json:"qqs,omitempty"`
	Phones       []string `json:"phones,omitempty"`
	ContactNames []string `json:"contactNames,omitempty"`
}

// ReviewRepo 是核对所需的存储动作。
//
// 与 Repo 分开：核对是管理端低频操作，不该污染面向用户的读路径接口。
type ReviewRepo interface {
	// ListReviewCandidates 取待核对样本。
	//
	// 排序规则（实现方保证）：
	//   1. conflict_count DESC（被重复提交的优先）
	//   2. feed_at DESC（新的优先）
	// 只返回 review_status='pending' 且未软删的。
	ListReviewCandidates(ctx context.Context, limit int) ([]*Item, error)

	// SetReviewStatus 写核对结果。
	//
	// status 只接受 pending/verified/suspicious（由调用方校验）。
	// reviewedBy 记管理员 user_id。
	SetReviewStatus(ctx context.Context, id int64, status string, reviewedBy int64) error
}

// RegisterReview 挂载管理端核对端点。
//
// 调用方必须把这几条挂在**管理端鉴权**下（与 /admin/* 同组），
// 本函数不做权限判断——那属于装配层的路由分组职责。
func RegisterReview(r gin.IRouter, svc *Service) {
	r.GET("/admin/feed/review", reviewListHandler(svc))
	r.POST("/admin/feed/review/:id", reviewSubmitHandler(svc))
}

// reviewListHandler 返回待核对样本。
func reviewListHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.reviewRepo == nil {
			c.JSON(http.StatusServiceUnavailable, errorResponse{
				Code: "review_unavailable", Message: "核对功能未启用",
			})
			return
		}

		// 默认 10 条；上限 50。管理员一次看太多没意义。
		limit := 10
		if raw := c.Query("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				if n > 50 {
					n = 50
				}
				limit = n
			}
		}

		items, err := svc.reviewRepo.ListReviewCandidates(c.Request.Context(), limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "取待核对样本失败",
			})
			return
		}

		out := make([]ReviewCandidate, 0, len(items))
		for _, it := range items {
			out = append(out, candidateOf(it))
		}
		c.JSON(http.StatusOK, gin.H{
			"items": out,
			"count": len(out),
		})
	}
}

// reviewSubmitHandler 记录管理员对一条内容的判断。
func reviewSubmitHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if svc.reviewRepo == nil {
			c.JSON(http.StatusServiceUnavailable, errorResponse{
				Code: "review_unavailable", Message: "核对功能未启用",
			})
			return
		}

		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "id 不是正整数",
			})
			return
		}

		var req struct {
			// Status 只接受 verified / suspicious。
			//
			// 不接受 pending：那等于「撤销核对」，是另一种操作，
			// 客户端要做就应该走独立端点（语义清楚，不会误用）。
			Status string `json:"status"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "请求体不是合法 JSON",
			})
			return
		}

		if req.Status != ReviewVerified && req.Status != ReviewSuspicious {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code:    codeInvalidParams,
				Message: "status 只接受 verified 或 suspicious",
			})
			return
		}

		// 操作者：从上下文取（与其它管理端点同口径）。
		reviewer, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "需要登录",
			})
			return
		}

		if err := svc.reviewRepo.SetReviewStatus(
			c.Request.Context(), id, req.Status, reviewer); err != nil {
			if errors.Is(err, ErrNotFound) {
				c.JSON(http.StatusNotFound, errorResponse{
					Code: codeNotFound, Message: "内容不存在",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "写核对结果失败",
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{"id": id, "status": req.Status})
	}
}

// candidateOf 把内部 Item 翻成管理端视图。
//
// 只挑核对时真正要看的内容：标题、摘要、时间、地点、类型、
// 以及**参与方式和联系人原文**（伪造活动最常改的就是这几个）。
func candidateOf(it *Item) ReviewCandidate {
	out := ReviewCandidate{
		ID:               it.ID,
		SourceID:         it.SourceID,
		Title:            it.Title,
		Summary:          it.Summary,
		FeedAt:           it.FeedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		FirstSubmittedBy: it.FirstSubmittedBy,
		ConflictCount:    it.ConflictCount,
		ReviewStatus:     it.ReviewStatus,
	}
	if it.Payload != nil {
		var p struct {
			Addr         string   `json:"addr"`
			TypeName     string   `json:"typeName"`
			GroupName    string   `json:"groupName"`
			GroupNos     []string `json:"groupNos"`
			QQs          []string `json:"qqs"`
			Phones       []string `json:"phones"`
			ContactNames []string `json:"contactNames"`
		}
		if jsonUnmarshal(it.Payload, &p) == nil {
			out.Addr = p.Addr
			out.TypeName = p.TypeName
			out.GroupName = p.GroupName
			out.GroupNos = p.GroupNos
			out.QQs = p.QQs
			out.Phones = p.Phones
			out.ContactNames = p.ContactNames
		}
	}
	return out
}
