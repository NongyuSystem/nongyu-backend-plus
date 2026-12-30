package post

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

const (
	// MaxReportReasonLen 是举报原因的字节长度上限（与 ValidateText 口径一致）。
	MaxReportReasonLen = 100
	// MaxReportNoteLen 是举报补充说明的字节长度上限；选填。
	MaxReportNoteLen = 500
)

// Report 是一条用户举报记录。
//
// 举报人与举报理由/补充说明只用于服务端留存与后续管理端审核，
// 绝不下发给被举报者；被举报者只会收到一条不含举报人身份的站内通知。
type Report struct {
	ID         int64
	TargetType TargetType
	TargetID   int64
	// PostID 是所属帖子 id（举报帖子时等于 TargetID；举报评论时为评论所在帖子）。
	PostID     int64
	ReporterID int64
	Reason     string
	Note       string
	CreatedAt  time.Time
}

// ReportInput 是举报请求体里用户可填写的部分。
type ReportInput struct {
	Reason string
	Note   string
}

// validateReportInput 去首尾空白并校验举报原因/补充说明长度。
func validateReportInput(in ReportInput) (reason, note string, err error) {
	reason = strings.TrimSpace(in.Reason)
	note = strings.TrimSpace(in.Note)
	if err := ValidateText("举报原因", reason, MaxReportReasonLen); err != nil {
		return "", "", err
	}
	if note != "" {
		if err := ValidateText("补充说明", note, MaxReportNoteLen); err != nil {
			return "", "", err
		}
	}
	return reason, note, nil
}

// ReportPost 举报一条帖子。
//
// 同一举报人对同一帖子重复举报按幂等成功处理（created=false），且只在首次落库时
// 触发通知，避免重复提醒被举报者。不能举报自己的帖子——否则既无意义，也会
// 让通知收件人与动作人相同而被过滤成「静默成功」的假象。
func (s *Service) ReportPost(ctx context.Context, reporterID, postID int64, in ReportInput) (bool, error) {
	if reporterID <= 0 {
		return false, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	if postID <= 0 {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	reason, note, err := validateReportInput(in)
	if err != nil {
		return false, err
	}
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil {
		return false, err
	}
	if p.Deleted() {
		return false, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	if p.AuthorID == reporterID {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "不能举报自己的帖子")
	}
	created, err := s.repo.AddReport(ctx, &Report{
		TargetType: TargetPost, TargetID: postID, PostID: postID,
		ReporterID: reporterID, Reason: reason, Note: note, CreatedAt: s.clock.Now(),
	})
	if err != nil {
		return false, err
	}
	if created {
		s.fire(ctx, Actor{Action: "report:post", ActorID: reporterID, PostID: postID})
	}
	return created, nil
}

// ReportComment 举报一条评论（回复）。
//
// 与删评论 / 评论点赞同口径校验父资源归属：replyID 必须存在、未软删且
// 属于 URL 里的 postID，否则一律 not_found，不泄露其它帖子评论是否存在。
func (s *Service) ReportComment(ctx context.Context, reporterID, postID, replyID int64, in ReportInput) (bool, error) {
	if reporterID <= 0 {
		return false, apperr.Errorf(apperr.CodeUnauthorized, "缺少已认证身份")
	}
	if postID <= 0 {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "帖子 id 非法")
	}
	if replyID <= 0 {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "评论 id 非法")
	}
	reason, note, err := validateReportInput(in)
	if err != nil {
		return false, err
	}
	p, err := s.repo.FindByID(ctx, postID)
	if err != nil {
		return false, err
	}
	if p.Deleted() {
		return false, apperr.Errorf(apperr.CodeNotFound, "帖子不存在")
	}
	r, err := s.repo.FindReplyByID(ctx, replyID)
	if err != nil || r.Deleted() || r.PostID != postID {
		return false, apperr.Errorf(apperr.CodeNotFound, "评论不存在")
	}
	if r.AuthorID == reporterID {
		return false, apperr.Errorf(apperr.CodeValidationFailed, "不能举报自己的评论")
	}
	created, err := s.repo.AddReport(ctx, &Report{
		TargetType: TargetComment, TargetID: replyID, PostID: postID,
		ReporterID: reporterID, Reason: reason, Note: note, CreatedAt: s.clock.Now(),
	})
	if err != nil {
		return false, err
	}
	if created {
		s.fire(ctx, Actor{Action: "report:comment", ActorID: reporterID, PostID: postID, ReplyID: replyID})
	}
	return created, nil
}

// ---------- HTTP handlers ----------

// reportRequest 是举报接口请求体。两个端点共用同一形状：
// reason 必填，note 选填（客户端举报弹层里的「补充说明」）。
type reportRequest struct {
	Reason string `json:"reason"`
	Note   string `json:"note"`
}

func reportPostHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			id, err := parseID(c.Param("id"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			var body reportRequest
			if err := c.ShouldBindJSON(&body); err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
				return
			}
			if _, err := svc.ReportPost(c.Request.Context(), uid, id, ReportInput{
				Reason: body.Reason, Note: body.Note,
			}); err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})
	}
}

func reportCommentHandler(svc *Service, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		apperr.WithUser(c, userIDOf, func(uid int64) {
			postID, err := parseID(c.Param("id"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			replyID, err := parseID(c.Param("replyId"))
			if err != nil {
				apperr.WriteGin(c, err)
				return
			}
			var body reportRequest
			if err := c.ShouldBindJSON(&body); err != nil {
				apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求体非法"))
				return
			}
			if _, err := svc.ReportComment(c.Request.Context(), uid, postID, replyID, ReportInput{
				Reason: body.Reason, Note: body.Note,
			}); err != nil {
				apperr.WriteGin(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})
	}
}
