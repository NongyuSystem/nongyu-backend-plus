package post

// 敏感词库的管理端点（migrations/0031）。
//
// 挂在 adminGroup（ScopeAdmin + AdminOnly）上，由装配层做鉴权。
//
// ## 为什么每次写操作都要 Invalidate
//
// 前缀树是懒加载 + 显式失效（见 moderation.go 的 ModeratorCache）。
// 管理端加完词如果忘了失效，会出现「加了但没生效」——而管理员
// 的判断依据正是「加完马上试一下」，这种不一致最容易被当成 bug 报上来。
// 所以把失效放进 handler，而不是让调用方自己记得调。

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform/mail"
)

// moderationWordView 是词库条目的对外形状。
type moderationWordView struct {
	ID       int64  `json:"id"`
	Word     string `json:"word"`
	Category string `json:"category"`
	Enabled  bool   `json:"enabled"`
	Source   string `json:"source"`
}

func viewOfWord(w ModerationWord) moderationWordView {
	return moderationWordView{
		ID: w.ID, Word: w.Word, Category: w.Category,
		Enabled: w.Enabled, Source: w.Source,
	}
}

// RegisterModerationWords 挂载敏感词库的管理端点。
//
//	cache 可为 nil（未启用审核时）：此时只做增删改查，不失效任何缓存。
//	audit 可为 nil：审计不可用时只记日志。
func RegisterModerationWords(r gin.IRouter, repo ModerationWordRepo, cache *ModeratorCache, audit mail.AuditStore, logger *slog.Logger) {
	if repo == nil {
		return
	}
	h := &moderationWordHandler{repo: repo, cache: cache, audit: audit, logger: logger}

	r.GET("/admin/moderation/words", h.list)
	r.POST("/admin/moderation/words", h.create)
	r.PATCH("/admin/moderation/words/:id", h.setEnabled)
	r.DELETE("/admin/moderation/words/:id", h.delete)
}

type moderationWordHandler struct {
	repo   ModerationWordRepo
	cache  *ModeratorCache
	audit  mail.AuditStore
	logger *slog.Logger
}

// invalidate 让前缀树失效，使新词立刻生效。
func (h *moderationWordHandler) invalidate() {
	if h.cache != nil {
		h.cache.Invalidate()
	}
}

// auditWrite 记一次词库变更。
//
// 词库变更是**影响全站发帖行为**的操作，必须留痕：
// 出了「某个正常词被误拦」的问题，要能查是谁什么时候加的。
func (h *moderationWordHandler) auditWrite(c *gin.Context, action, detail string) {
	if h.audit == nil {
		if h.logger != nil {
			h.logger.Info("敏感词库变更", "action", action, "detail", detail)
		}
		return
	}
	uid := c.GetString("nongyu_user_id")
	h.audit.Append(c.Request.Context(), mail.AuditEntry{
		RequestID:  c.GetString("nongyu_request_id"),
		UserID:     uid,
		Action:     "moderation_word_" + action,
		Target:     "post",
		Result:     detail,
		OccurredAt: nowForAudit(),
	})
}

// list 返回全部词（含停用），供管理端展示。
func (h *moderationWordHandler) list(c *gin.Context) {
	words, err := h.repo.List(c.Request.Context())
	if err != nil {
		apperr.WriteGin(c, err)
		return
	}
	items := make([]moderationWordView, 0, len(words))
	for _, w := range words {
		items = append(items, viewOfWord(w))
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

type createWordRequest struct {
	Word     string `json:"word"`
	Category string `json:"category"`
	// Enabled 缺省为 true（加词通常就是要启用）。
	Enabled *bool  `json:"enabled"`
	Source  string `json:"source"`
}

// create 新增一条词。已存在时返回 409。
func (h *moderationWordHandler) create(c *gin.Context) {
	var in createWordRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
		return
	}
	word := strings.TrimSpace(in.Word)
	if word == "" {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "word 不能为空"))
		return
	}
	if len([]rune(word)) > 40 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "word 过长（上限 40 字）"))
		return
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	created, err := h.repo.Create(c.Request.Context(), ModerationWord{
		Word: word, Category: in.Category, Enabled: enabled, Source: in.Source,
	})
	if errors.Is(err, ErrWordExists) {
		c.JSON(http.StatusConflict, gin.H{
			"code": "word_exists", "message": "该词已存在",
		})
		return
	}
	if err != nil {
		apperr.WriteGin(c, err)
		return
	}

	h.invalidate()
	h.auditWrite(c, "create", created.Word)
	c.JSON(http.StatusCreated, viewOfWord(created))
}

type setEnabledRequest struct {
	Enabled *bool `json:"enabled"`
}

// setEnabled 启停一条词。
func (h *moderationWordHandler) setEnabled(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "id 非法"))
		return
	}
	var in setEnabledRequest
	if err := c.ShouldBindJSON(&in); err != nil || in.Enabled == nil {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 enabled"))
		return
	}
	if err := h.repo.SetEnabled(c.Request.Context(), id, *in.Enabled); err != nil {
		if errors.Is(err, ErrWordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"code": "not_found", "message": "词不存在"})
			return
		}
		apperr.WriteGin(c, err)
		return
	}
	h.invalidate()
	h.auditWrite(c, "set_enabled", strconv.FormatInt(id, 10))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// delete 物理删除一条词。
func (h *moderationWordHandler) delete(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "id 非法"))
		return
	}
	if err := h.repo.Delete(c.Request.Context(), id); err != nil {
		if errors.Is(err, ErrWordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"code": "not_found", "message": "词不存在"})
			return
		}
		apperr.WriteGin(c, err)
		return
	}
	h.invalidate()
	h.auditWrite(c, "delete", strconv.FormatInt(id, 10))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// nowForAudit 返回审计条目的事件时刻。
//
// 单独抽出来是为了将来注入 Clock 时只改一处。目前审计只需要
// 「大致时刻」，用系统时间足够。
func nowForAudit() time.Time { return time.Now() }
