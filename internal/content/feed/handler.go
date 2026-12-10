package feed

// 本文件是内容流的 HTTP 传输层：只做「翻译请求 → 调 Service → 写响应」。
//
// 端点：
//
//	GET /feed?source=&pinned=&from=&to=&q=&cursor=&limit=
//
// 筛选与搜索都在同一个端点上，因为它们的**结果形态相同**（都是一页流内容），
// 分成两个端点会让客户端必须判断「我现在是筛选还是搜索」——
// 而用户的心智里这就是一个列表的两种收窄方式。
//
// 但两者在实现上必须分开处理：
//   - 筛选是结构化条件（走索引）；
//   - 搜索是自由文本（走 trgm）。
// 见 feed.Query 的字段注释。

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// jsonUnmarshal 包一层是为了让 handler 文件不必到处 import encoding/json
// （只有 payload 一处需要）。放这里而不是 feed.go：它纯属传输层细节。
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// 错误码。客户端按 code 分支，不要匹配 message 文案。
const (
	codeInvalidSource = "invalid_source"
	codeInvalidCursor = "invalid_cursor"
	codeInvalidParams = "invalid_params"
	codeNotFound      = "feed_not_found"
	codeInternal      = "internal_error"
)

// Register 挂载内容流路由。
//
// 读取内容流需要登录（内容本身是公共可见的，但本仓的公开只读清单
// publicReadablePaths 已刻意清空，所有业务内容都要求会话）。
func Register(r gin.IRouter, svc *Service) {
	r.GET("/feed", listHandler(svc))
	r.GET("/feed/:id", detailHandler(svc))
	// 二课帖回灌：客户端抓完 actList、解析成结构化字段后提交。
	// 后端不代持 PU token（仓内既有决策），只用它做入库与分层。
	r.POST("/feed/secondclass/activities", submitActivitiesHandler(svc))
}

// submitActivitiesRequest 是回灌请求体。
//
// activities 直接复用 ActivityInput：字段名与上游 actList 对齐，
// 客户端只需把解析结果原样塞进来。
type submitActivitiesRequest struct {
	// IngestToken 是 cacheMiss 下发的回灌票据（严格一次性）。
	//
	// 必填。没有它就无法追溯「这批内容是谁提交的」，也无法阻止
	// 一次票据被无限复用去灌库。
	IngestToken string `json:"ingestToken"`

	Activities []ActivityInput `json:"activities"`
}

// IngestTicketVerifier 校验并消费回灌票据。
//
// 由 secondclass.Service 适配实现（见 app 装配层的 feedIngestVerifier）。
// 定义在这里而不是 import school/secondclass，是为了让 feed 这个通用内容域
// 不依赖具体学校域 —— 将来接第二个学校的二课只需换一个实现。
type IngestTicketVerifier interface {
	// ConsumeIngestTicket 校验并一次性消费票据。
	//
	// 返回票据绑定的 dataType（调用方需确认是 actList）。
	ConsumeIngestTicket(token, userID string) (dataType string, err error)
}

// consumeTicket 校验并消费票据，返回 nil 表示通过。
func consumeTicket(svc *Service, token, userID string) error {
	if svc.tickets == nil {
		// 未装配票据验证器：拒绝而不是放行。
		return ErrTicketsUnavailable
	}
	if strings.TrimSpace(token) == "" {
		return ErrTicketMissing
	}
	dt, err := svc.tickets.ConsumeIngestTicket(token, userID)
	if err != nil {
		return err
	}
	// 票据只允许用于 actList 回灌。别的 dataType 的票据拿到这里来用
	// 说明客户端搞错了，或者是跨类型挪用的尝试。
	if dt != IngestDataTypeActList {
		return ErrTicketWrongScope
	}
	return nil
}

// 票据相关错误（feed 侧口径）。
var (
	ErrTicketsUnavailable = errors.New("feed: 回灌票据验证器未装配")
	ErrTicketMissing      = errors.New("feed: 缺少回灌票据")
	ErrTicketExpired      = errors.New("feed: 回灌票据已过期")
	ErrTicketUsed         = errors.New("feed: 回灌票据已被使用")
	ErrTicketInvalid      = errors.New("feed: 回灌票据无效")
	ErrTicketWrongUser    = errors.New("feed: 回灌票据不属于当前用户")
	ErrTicketWrongScope   = errors.New("feed: 回灌票据不适用于该操作")
)

// IngestDataTypeActList 是允许回灌的 dataType 名。
//
// 与 secondclass.DataTypeActList 的值一致，但**不 import 那个包**：
// 这里只依赖字符串契约，改二课侧名字时两边一起改（有测试守着）。
const IngestDataTypeActList = "actList"

// ticketErrorView 把票据错误映射成对外错误码与文案。
func ticketErrorView(err error) (code, msg string) {
	switch {
	case errors.Is(err, ErrTicketsUnavailable):
		return "ingest_unavailable", "回灌功能未启用"
	case errors.Is(err, ErrTicketMissing):
		return "ingest_ticket_missing", "缺少回灌票据（请先调用 cache_miss 获取配方）"
	case errors.Is(err, ErrTicketExpired):
		return "ingest_ticket_expired", "回灌票据已过期，请重新获取配方"
	case errors.Is(err, ErrTicketUsed):
		return "ingest_ticket_used", "回灌票据已被使用（一次性）"
	case errors.Is(err, ErrTicketWrongUser):
		return "ingest_ticket_invalid", "回灌票据不属于当前用户"
	case errors.Is(err, ErrTicketWrongScope):
		return "ingest_ticket_invalid", "回灌票据不适用于该操作"
	default:
		return "ingest_ticket_invalid", "回灌票据无效"
	}
}

func submitActivitiesHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := userIDOf(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, errorResponse{
				Code: "unauthorized", Message: "需要登录",
			})
			return
		}

		var req submitActivitiesRequest
		// 上限 1 MiB：单页 20 条约几十 KB，留足余量。
		// 用 MaxBytesReader 在读取层就截断，不先读进内存再判长度。
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "请求体不是合法 JSON 或超过 1MiB",
			})
			return
		}

		// 票据校验是硬门槛：没有有效票据一律拒绝。
		//
		// 这一步挡掉的是「任意登录用户无限灌库」——票据必须先从
		// cacheMiss 拿到，15 分钟有效、严格一次性。
		userIDStr := strconv.FormatInt(userID, 10)
		if err := consumeTicket(svc, req.IngestToken, userIDStr); err != nil {
			code, msg := ticketErrorView(err)
			c.JSON(http.StatusForbidden, errorResponse{Code: code, Message: msg})
			return
		}

		res, err := svc.SubmitActivities(c.Request.Context(), userID, ViaIngest, req.Activities)
		if err != nil {
			if errors.Is(err, ErrTooManyActivities) {
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidParams, Message: err.Error(),
				})
				return
			}
			// 记一次失败：连续失败会触发退避，避免客户端反复重试打爆上游。
			_ = svc.RecordIngestFailure(c.Request.Context(), err.Error())
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "提交活动失败",
			})
			return
		}

		// 成功回灌：更新「上次回灌时间」，下次 /feed 就不再下发配方。
		//
		// 只有 accepted > 0 才算有效回灌——全部被跳过（脏数据）时
		// 数据并没有变新，不该重置新鲜度。
		if res.Accepted > 0 {
			if rerr := svc.RecordIngestSuccess(c.Request.Context()); rerr != nil &&
				svc.Logger() != nil {
				svc.Logger().Warn("记录回灌时间失败（不影响提交结果）",
					"err", rerr.Error())
			}
		}

		c.JSON(http.StatusOK, res)
	}
}

// errorResponse 与其它域保持同形。
type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// itemView 是单条内容的对外视图。
//
// 不直接序列化 Item：里面 Payload 是 []byte（会被 base64 成乱码），
// 且将来可能加内部字段（排序权重等）不该透出去。
type itemView struct {
	ID         int64  `json:"id"`
	SourceType string `json:"sourceType"`
	SourceID   int64  `json:"sourceId"`
	Title      string `json:"title"`
	Summary    string `json:"summary,omitempty"`
	CoverURL   string `json:"coverUrl,omitempty"`

	FeedAt    string `json:"feedAt"`
	Pinned    bool   `json:"pinned"`
	ExpiresAt string `json:"expiresAt,omitempty"`

	Sponsored bool `json:"sponsored,omitempty"`

	// Payload 原样透出为 JSON（不是 base64 串）。
	// 各源特有字段由客户端按 sourceType 解释。
	Payload any `json:"payload,omitempty"`
}

// listResponse 是 GET /feed 的响应。
type listResponse struct {
	Items   []itemView `json:"items"`
	Next    string     `json:"next,omitempty"`
	HasMore bool       `json:"hasMore"`

	// Refresh 只在「无条件第一页且数据过期」时出现。
	//
	// 客户端拿到它就按 recipe 抓 i川农，再 POST 回灌端点（带 ingestToken）。
	// 其它情况（翻页/筛选/搜索/数据还新）该字段为空。
	Refresh *RefreshHint `json:"refresh,omitempty"`
}

func viewOf(it *Item) itemView {
	v := itemView{
		ID:         it.ID,
		SourceType: string(it.SourceType),
		SourceID:   it.SourceID,
		Title:      it.Title,
		Summary:    it.Summary,
		CoverURL:   it.CoverURL,
		FeedAt:     it.FeedAt.UTC().Format(time.RFC3339),
		Pinned:     it.Pinned,
		Sponsored:  it.Sponsored,
	}
	if it.ExpiresAt != nil {
		v.ExpiresAt = it.ExpiresAt.UTC().Format(time.RFC3339)
	}
	// Payload 是原始 JSON 字节，直接作为 any 传给 gin 会被 base64。
	// 这里保留原始字节由 gin 的 json 编码处理需要先解成 any；
	// 解析失败时丢空——payload 是附加信息，不值得因此让整条内容不可见。
	if len(it.Payload) > 0 {
		var raw any
		if err := jsonUnmarshal(it.Payload, &raw); err == nil {
			v.Payload = raw
		}
	}
	return v
}

func listHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		q := Query{}

		// 来源：未知值报 400，不静默退化成「不过滤」
		if raw := strings.TrimSpace(c.Query("source")); raw != "" {
			q.Source = SourceType(raw)
		}

		// 置顶三态：只有显式传 true/false 才筛
		if raw := strings.TrimSpace(c.Query("pinned")); raw != "" {
			b, err := strconv.ParseBool(raw)
			if err != nil {
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidParams, Message: "pinned 只能是 true 或 false",
				})
				return
			}
			q.Pinned = &b
		}

		// 时间范围：RFC3339。格式错要报错——
		// 静默忽略会让用户以为筛了时间，实际拿到全部内容。
		if raw := strings.TrimSpace(c.Query("from")); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidParams, Message: "from 需 RFC3339",
				})
				return
			}
			q.From = t
		}
		if raw := strings.TrimSpace(c.Query("to")); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidParams, Message: "to 需 RFC3339",
				})
				return
			}
			q.To = t
		}
		// 范围自洽性：from > to 是明显的调用方错误，报错比返回空列表有用。
		if !q.From.IsZero() && !q.To.IsZero() && q.From.After(q.To) {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "from 不能晚于 to",
			})
			return
		}

		q.Keyword = strings.TrimSpace(c.Query("q"))

		limit := 0
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidParams, Message: "limit 需为整数",
				})
				return
			}
			limit = n
		}

		page, err := svc.List(c.Request.Context(), q, c.Query("cursor"), limit)
		if err != nil {
			switch {
			case errors.Is(err, ErrInvalidSource):
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidSource, Message: err.Error(),
				})
			case errors.Is(err, ErrInvalidCursor):
				c.JSON(http.StatusBadRequest, errorResponse{
					Code: codeInvalidCursor, Message: "游标无法解析",
				})
			default:
				c.JSON(http.StatusInternalServerError, errorResponse{
					Code: codeInternal, Message: "读取内容流失败",
				})
			}
			return
		}

		resp := listResponse{
			Items:   make([]itemView, 0, len(page.Items)),
			HasMore: page.HasMore,
		}
		for _, it := range page.Items {
			resp.Items = append(resp.Items, viewOf(it))
		}
		if page.HasMore {
			resp.Next = EncodeCursor(page.Next)
		}

		// 回灌判定：只有「无条件第一页」才考虑下发刷新配方。
		//
		// 为什么限定这种请求：只有它代表「用户在拉取全量首屏」。
		// 翻页、筛选、搜索都不该触发回灌——那会让客户端在用户
		// 只是翻到第 3 页时突然去抓一遍二课接口。
		//
		// limit **不参与判定**：它只影响返回条数，不影响请求语义。
		if IsUnconditionalFirstPage(q, c.Query("cursor")) {
			uid, _ := userIDOf(c)
			// 失败只记日志，不影响 feed 返回——刷新是增强功能。
			if hint, herr := svc.MaybeOfferRefresh(c.Request.Context(), strconv.FormatInt(uid, 10)); herr == nil {
				resp.Refresh = hint
			} else if svc.Logger() != nil {
				svc.Logger().Warn("判定刷新失败（不影响 feed 返回）",
					"err", herr.Error())
			}
		}

		c.JSON(http.StatusOK, resp)
	}
}

func detailHandler(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, errorResponse{
				Code: codeInvalidParams, Message: "id 需为正整数",
			})
			return
		}
		it, err := svc.Get(c.Request.Context(), id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				c.JSON(http.StatusNotFound, errorResponse{
					Code: codeNotFound, Message: "内容不存在",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, errorResponse{
				Code: codeInternal, Message: "读取内容失败",
			})
			return
		}
		c.JSON(http.StatusOK, viewOf(it))
	}
}
