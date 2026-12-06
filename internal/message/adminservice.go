package message

// 消息域管理端的业务逻辑。
//
// 两个方法都**不校验 admin 身份**：那是装配层 AdminOnly 中间件的职责，
// 本层只管「怎么做」。权限判定散写到业务层必然漏一处，而漏掉的那一处就是越权入口。

import (
	"context"
	"strings"

	"nongyu-backend-plus/internal/apperr"
)

// AdminList 跨用户查询消息（管理端）。
//
// recipientID <= 0 表示不按收件人过滤。这是管理端排障的核心能力
// （例如「这个人说没收到通知」，需要按收件人查）。
func (s *Service) AdminList(ctx context.Context, recipientID int64, kind Kind, after PageCursor, limit int) ([]*Message, error) {
	return s.repo.AdminList(ctx, recipientID, kind, after, normalizeLimit(limit))
}

// AdminNotifyInput 是管理员发通知的入参。
type AdminNotifyInput struct {
	Title          string
	Body           string
	RecipientIDs   []int64
	SourceDomain   string
	SourceObjectID string
	// Operator 是发起的管理员 id（十进制串），写进 sourceObjectId 用于追溯，
	// 不参与幂等键：同一份公告由不同管理员各发一次，应当合并而不是产生两条。
	Operator string
}

// AdminNotify 给一批用户发通知，返回**失败**的收件人 id 列表。
//
// 三条设计决定：
//  1. **逐人写入、部分失败不回滚**：给 500 人发通知，其中 3 人写失败时，
//     回滚已成功的 497 条只会让效果更差。返回失败名单由调用方决定是否重试。
//  2. **走通知通道（UpsertNotification）而不是内部信**：管理员公告是「一条内容
//     多人可见」，不是点对点私信。通知按 (收件人, kind, sourceDomain, sourceObjectId)
//     幂等合并，重复发不会刷屏。
//  3. **SourceObjectID 为空时自动生成**：没有幂等键就无法合并，会让每次重发
//     都新增一条。用标题哈希兜底，让「同样的标题」天然幂等。
func (s *Service) AdminNotify(ctx context.Context, in AdminNotifyInput) ([]int64, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "标题不能为空")
	}
	if len([]rune(title)) > MaxTitleLen {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "标题超长（最多 %d 字）", MaxTitleLen)
	}
	if len(in.RecipientIDs) == 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "收件人不能为空")
	}

	source := in.SourceDomain
	if source == "" {
		source = "admin"
	}
	objectID := in.SourceObjectID
	if objectID == "" {
		// 没有显式幂等键时用标题兜底：同标题的公告天然是「同一条」。
		objectID = "title:" + shortHash(title)
	}

	failed := make([]int64, 0)
	for _, rid := range in.RecipientIDs {
		if rid <= 0 {
			failed = append(failed, rid)
			continue
		}
		// 直接调 UpsertNotification 而不是 Emit：
		// Emit 里有 IsSelfEmit 过滤（「自己触发的动作不通知自己」），那是给
		// 业务派生用的。管理员发通知是显式的「我要通知你」，与管理员的身份无关，
		// 不能因为「管理员恰好也是收件人」就被静默丢掉。
		_, err := s.repo.UpsertNotification(ctx,
			NotificationKey{
				RecipientID:    rid,
				SourceDomain:   source,
				SourceObjectID: objectID,
			},
			title, in.Body, s.clock.Now())
		if err != nil {
			failed = append(failed, rid)
		}
	}
	return failed, nil
}

// shortHash 生成短哈希（FNV-1a），只用于幂等键，不做安全用途。
func shortHash(s string) string {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	const hexdigits = "0123456789abcdef"
	buf := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		buf[i] = hexdigits[h&0xf]
		h >>= 4
	}
	return string(buf)
}
