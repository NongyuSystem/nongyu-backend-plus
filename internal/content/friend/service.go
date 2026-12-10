package friend

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"unicode/utf8"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// Limiter 是「按发送者限频」的注入接缝，接口与 message.Limiter 一致。
// nil 表示不限频。返回 error 表示限流后端不可判定，按失败即拒绝处理。
type Limiter interface {
	Allow(ctx context.Context, key string) (bool, error)
}

// RequestLimitKey 生成发好友申请的限流键（按发送者隔离）。
func RequestLimitKey(senderID int64) string {
	return "friend:req:" + strconv.FormatInt(senderID, 10)
}

// UserExistsFunc 判定用户 id 是否对应真实用户，由装配层注入
// （用户实体属身份域，本域不得 import）。nil 时一律当不存在（fail-closed）。
type UserExistsFunc func(ctx context.Context, userID int64) (bool, error)

// Options 是构造 Service 的依赖。
type Options struct {
	// Repo 必填，缺失即 panic（依赖缺失应在装配期暴露）。
	Repo Repo
	// Clock 可为 nil，默认真实时钟。
	Clock platform.Clock
	// UserExists 目标用户存在性校验；nil 则一律当不存在。
	UserExists UserExistsFunc
	// Limiter 发申请按发送者限频；nil 不限频。
	Limiter Limiter
}

// Service 是好友域业务逻辑：校验入参、判定归属、编排仓储的原子操作、触发 hook。
type Service struct {
	repo       Repo
	clock      platform.Clock
	userExists UserExistsFunc
	limiter    Limiter
	hook       func(Event)
}

// New 构造 Service。
func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("friend: Options.Repo 必填")
	}
	if opts.Clock == nil {
		opts.Clock = platform.NewRealClock()
	}
	return &Service{repo: opts.Repo, clock: opts.Clock, userExists: opts.UserExists, limiter: opts.Limiter}
}

// SetHook 设置事件钩子。应在装配期、服务对外之前调用（非并发安全）。
//
// Service 在**主流程成功提交后**同步调用 hook；hook 里的 panic 会被 recover，
// 不影响主流程。需要异步旁路由装配层自己包（hook 本身应快速返回）。
func (s *Service) SetHook(h func(Event)) { s.hook = h }

func (s *Service) fire(e Event) {
	if s.hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("friend: hook panic recovered: %v", r)
		}
	}()
	s.hook(e)
}

// errCannotAdd 是拉黑造成的统一提示：不透露是谁拉黑了谁。
func errCannotAdd() error { return apperr.Errorf(apperr.CodeForbidden, "无法添加该用户") }

// SendResult 是 SendRequest 的结果。
type SendResult struct {
	Request *Request
	// AutoAccepted 为 true 表示对方此前已向我发过 pending，
	// 本次直接同意并建立了好友关系，Request 是那条被同意的（对方发的）申请。
	AutoAccepted bool
}

// ValidateMessage 校验附言长度（按 rune），纯函数。
func ValidateMessage(msg string) error {
	if utf8.RuneCountInString(msg) > MaxMessageRunes {
		return apperr.Errorf(apperr.CodeValidationFailed, "附言最长 %d 个字符", MaxMessageRunes)
	}
	return nil
}

// SendRequest 发好友申请。
//
// 校验顺序固定：入参 → 自加 → 目标存在 → 拉黑 → 已是好友 → 对向 pending（自动同意）
// → 限频 → 落库（同向重复由存储唯一索引兜底为 Conflict）。
// 限频放最后，让非法请求不消耗配额；自动同意不消耗配额（它不制造新申请）。
func (s *Service) SendRequest(ctx context.Context, from, to int64, message string) (*SendResult, error) {
	if from <= 0 || to <= 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "用户 id 非法")
	}
	if from == to {
		return nil, apperr.Errorf(apperr.CodeSelfSendForbidden, "不能添加自己为好友")
	}
	if err := ValidateMessage(message); err != nil {
		return nil, err
	}
	if err := s.requireUser(ctx, to); err != nil {
		return nil, err
	}
	blocked, err := s.repo.IsBlocked(ctx, from, to)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, errCannotAdd()
	}
	friends, err := s.repo.AreFriends(ctx, from, to)
	if err != nil {
		return nil, err
	}
	if friends {
		return nil, apperr.Errorf(apperr.CodeConflict, "已经是好友")
	}
	// 同向已有 pending：先查一次给出明确提示，并发漏过的由唯一索引兜底。
	if dup, err := s.repo.FindPending(ctx, from, to); err != nil {
		return nil, err
	} else if dup != nil {
		return nil, apperr.Errorf(apperr.CodeConflict, "已发送过申请，请等待对方处理")
	}
	// 对方已向我发过 pending：不再制造一条反向申请，直接走同意路径。
	if rev, err := s.repo.FindPending(ctx, to, from); err != nil {
		return nil, err
	} else if rev != nil {
		acc, err := s.repo.AcceptRequest(ctx, rev.ID, from, s.clock.Now())
		if err != nil {
			return nil, err
		}
		s.fire(Event{Kind: EventRequestAccepted, FromUserID: acc.FromUserID, ToUserID: acc.ToUserID, RequestID: acc.ID, Message: acc.Message})
		return &SendResult{Request: acc, AutoAccepted: true}, nil
	}
	if s.limiter != nil {
		ok, err := s.limiter.Allow(ctx, RequestLimitKey(from))
		if err != nil {
			return nil, fmt.Errorf("friend: 限流判定失败: %w", err)
		}
		if !ok {
			return nil, apperr.Errorf(apperr.CodeRateLimited, "操作过于频繁，请稍后再试")
		}
	}
	now := s.clock.Now()
	r := &Request{FromUserID: from, ToUserID: to, Message: message, Status: StatusPending, CreatedAt: now, UpdatedAt: now}
	if err := s.repo.CreateRequest(ctx, r); err != nil {
		return nil, err
	}
	s.fire(Event{Kind: EventRequestSent, FromUserID: from, ToUserID: to, RequestID: r.ID, Message: message})
	return &SendResult{Request: r}, nil
}

func (s *Service) requireUser(ctx context.Context, id int64) error {
	if s.userExists == nil {
		return apperr.Errorf(apperr.CodeRecipientNotFound, "用户不存在")
	}
	ok, err := s.userExists(ctx, id)
	if err != nil {
		return fmt.Errorf("friend: 校验用户存在性失败: %w", err)
	}
	if !ok {
		return apperr.Errorf(apperr.CodeRecipientNotFound, "用户不存在")
	}
	return nil
}

func checkID(id int64) error {
	if id <= 0 {
		return apperr.Errorf(apperr.CodeValidationFailed, "id 非法")
	}
	return nil
}

// AcceptRequest 同意申请（只有收件人可操作）。原子性由仓储保证。
func (s *Service) AcceptRequest(ctx context.Context, me, requestID int64) (*Request, error) {
	if err := checkID(requestID); err != nil {
		return nil, err
	}
	r, err := s.repo.AcceptRequest(ctx, requestID, me, s.clock.Now())
	if err != nil {
		return nil, err
	}
	s.fire(Event{Kind: EventRequestAccepted, FromUserID: r.FromUserID, ToUserID: r.ToUserID, RequestID: r.ID, Message: r.Message})
	return r, nil
}

// RejectRequest 拒绝申请（只有收件人可操作）。
func (s *Service) RejectRequest(ctx context.Context, me, requestID int64) (*Request, error) {
	if err := checkID(requestID); err != nil {
		return nil, err
	}
	return s.repo.RejectRequest(ctx, requestID, me, s.clock.Now())
}

// CancelRequest 撤回申请（只有申请人可操作）。
func (s *Service) CancelRequest(ctx context.Context, me, requestID int64) (*Request, error) {
	if err := checkID(requestID); err != nil {
		return nil, err
	}
	return s.repo.CancelRequest(ctx, requestID, me, s.clock.Now())
}

// ListRequestsResult 是申请列表的一页。Next 非 nil 表示可能还有更多。
type ListRequestsResult struct {
	Items []*Request
	Next  *PageCursor
}

func normLimit(limit int) int {
	if limit <= 0 {
		return DefaultPageSize
	}
	if limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

// ListRequests 列出我收到/发出的申请。pendingOnly=false 返回全部状态。
func (s *Service) ListRequests(ctx context.Context, me int64, dir Direction, pendingOnly bool, after PageCursor, limit int) (ListRequestsResult, error) {
	if dir != DirIncoming && dir != DirOutgoing {
		return ListRequestsResult{}, apperr.Errorf(apperr.CodeValidationFailed, "direction 必须是 incoming 或 outgoing")
	}
	limit = normLimit(limit)
	rows, err := s.repo.ListRequests(ctx, RequestFilter{UserID: me, Direction: dir, PendingOnly: pendingOnly}, after, limit)
	if err != nil {
		return ListRequestsResult{}, err
	}
	var next *PageCursor
	if len(rows) == limit {
		last := rows[len(rows)-1]
		next = &PageCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return ListRequestsResult{Items: rows, Next: next}, nil
}

// ListFriendsResult 是好友列表的一页。
type ListFriendsResult struct {
	Items []*Friendship
	Next  *PageCursor
}

// ListFriends 列出我的好友。
func (s *Service) ListFriends(ctx context.Context, me int64, after PageCursor, limit int) (ListFriendsResult, error) {
	limit = normLimit(limit)
	rows, err := s.repo.ListFriends(ctx, me, after, limit)
	if err != nil {
		return ListFriendsResult{}, err
	}
	var next *PageCursor
	if len(rows) == limit {
		last := rows[len(rows)-1]
		next = &PageCursor{CreatedAt: last.CreatedAt, ID: last.FriendID}
	}
	return ListFriendsResult{Items: rows, Next: next}, nil
}

// RemoveFriend 删好友（双向两行原子删除）。不是好友 → CodeNotFound。
func (s *Service) RemoveFriend(ctx context.Context, me, otherID int64) error {
	if err := checkID(otherID); err != nil {
		return err
	}
	if me == otherID {
		return apperr.Errorf(apperr.CodeNotFound, "好友不存在")
	}
	return s.repo.RemoveFriend(ctx, me, otherID)
}

// Block 拉黑：原子地写拉黑、断好友、作废双方 pending 申请。已拉黑视为成功。
func (s *Service) Block(ctx context.Context, me, targetID int64) error {
	if err := checkID(targetID); err != nil {
		return err
	}
	if me == targetID {
		return apperr.Errorf(apperr.CodeSelfSendForbidden, "不能拉黑自己")
	}
	if err := s.requireUser(ctx, targetID); err != nil {
		return err
	}
	return s.repo.Block(ctx, me, targetID, s.clock.Now())
}

// Unblock 取消拉黑，幂等。
func (s *Service) Unblock(ctx context.Context, me, targetID int64) error {
	if err := checkID(targetID); err != nil {
		return err
	}
	return s.repo.Unblock(ctx, me, targetID)
}

// ListBlocksResult 是黑名单的一页。
type ListBlocksResult struct {
	Items []*Block
	Next  *PageCursor
}

// ListBlocks 列出我拉黑的人。
func (s *Service) ListBlocks(ctx context.Context, me int64, after PageCursor, limit int) (ListBlocksResult, error) {
	limit = normLimit(limit)
	rows, err := s.repo.ListBlocks(ctx, me, after, limit)
	if err != nil {
		return ListBlocksResult{}, err
	}
	var next *PageCursor
	if len(rows) == limit {
		last := rows[len(rows)-1]
		next = &PageCursor{CreatedAt: last.CreatedAt, ID: last.BlockedID}
	}
	return ListBlocksResult{Items: rows, Next: next}, nil
}

// AreFriends 判断 a、b 是否互为好友。给聊天域等只读查询使用。
func (s *Service) AreFriends(ctx context.Context, a, b int64) (bool, error) {
	if a <= 0 || b <= 0 || a == b {
		return false, nil
	}
	return s.repo.AreFriends(ctx, a, b)
}

// CanInteract 判断 a、b 能否互动（聊天）：互为好友且任一方向都没拉黑。
//
// 两个条件都查，是因为 Block 虽会删好友，但两步之间或历史脏数据里
// 仍可能出现「是好友又被拉黑」，此处 fail-closed。
func (s *Service) CanInteract(ctx context.Context, a, b int64) (bool, error) {
	ok, err := s.AreFriends(ctx, a, b)
	if err != nil || !ok {
		return false, err
	}
	blocked, err := s.repo.IsBlocked(ctx, a, b)
	if err != nil {
		return false, err
	}
	return !blocked, nil
}
