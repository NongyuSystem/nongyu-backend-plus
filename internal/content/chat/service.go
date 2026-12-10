package chat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/pagination"
	"nongyu-backend-plus/internal/platform"
)

// Limiter 是「按用户限频」的注入接缝，接口与 message.Limiter 相同
// （各域不互相 import，故各自声明；装配层同一个限流器可同时满足）。
// nil 表示不限频。返回 error 表示限流后端不可判定：按失败即拒绝处理。
type Limiter interface {
	Allow(ctx context.Context, key string) (bool, error)
}

// SendLimitKey / UploadLimitKey 生成按用户隔离的限流键，导出便于装配层与测试对齐口径。
func SendLimitKey(userID int64) string   { return "chat:send:" + strconv.FormatInt(userID, 10) }
func UploadLimitKey(userID int64) string { return "chat:upload:" + strconv.FormatInt(userID, 10) }

// CanChatFunc 判定 a 与 b 能否聊天（装配层注入「互为好友且未拉黑」）。
//
// 为什么注入而不是本包去查好友表：好友属另一个业务域，业务域之间不得互相 import。
// nil 则一律 false —— fail-closed，装配遗漏只会让聊不起来，不会放行陌生人。
type CanChatFunc func(ctx context.Context, a, b int64) (bool, error)

// UserExistsFunc 判定用户 id 是否真实存在（可选）。
type UserExistsFunc func(ctx context.Context, userID int64) (bool, error)

// Options 是构造 Service 的依赖。
type Options struct {
	// Repo 必填（缺失即 panic：依赖缺失应在装配期暴露）。
	Repo Repo
	// Clock 可为 nil，默认真实时钟。
	Clock platform.Clock
	// Limiter 可为 nil（不限频）。key 形如 chat:send:<uid> / chat:upload:<uid>。
	Limiter Limiter
	// CanChat 单聊 / 拉人入群的准入判定；nil 则一律 false。
	CanChat CanChatFunc
	// UserExists 可选；非 nil 时在 CanChat 通过后再确认对方账号仍存在。
	UserExists UserExistsFunc
	// ObjectStore 可为 nil，此时图片功能关闭。
	ObjectStore platform.ObjectStore
	// Bus 实时事件总线；nil 则只落库不推送（客户端靠 Sync 补）。
	Bus Bus
}

// Service 是聊天域的业务逻辑。
//
// 它从不直接写本地 WebSocket 连接：所有实时事件一律先经 Bus，再由每个进程的 Hub
// 投递给本进程持有的连接。这样内存总线与 Redis 总线行为一致，多实例也不重不漏。
type Service struct {
	repo       Repo
	clock      platform.Clock
	limiter    Limiter
	canChat    CanChatFunc
	userExists UserExistsFunc
	objects    platform.ObjectStore
	bus        Bus
}

// New 构造 Service。
func New(opts Options) *Service {
	if opts.Repo == nil {
		panic("chat: Options.Repo 必填")
	}
	if opts.Clock == nil {
		opts.Clock = platform.NewRealClock()
	}
	return &Service{
		repo: opts.Repo, clock: opts.Clock, limiter: opts.Limiter,
		canChat: opts.CanChat, userExists: opts.UserExists,
		objects: opts.ObjectStore, bus: opts.Bus,
	}
}

func notFound() error {
	return apperr.Errorf(apperr.CodeNotFound, "会话不存在")
}

// ---------- 会话 ----------

// OpenDirect 打开（必要时创建）我与 peer 的单聊，幂等。
func (s *Service) OpenDirect(ctx context.Context, me, peer int64) (*ConversationView, error) {
	if me <= 0 || peer <= 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "用户 id 非法")
	}
	if peer == me {
		return nil, apperr.Errorf(apperr.CodeSelfSendForbidden, "不能和自己聊天")
	}
	if err := s.requireCanChat(ctx, me, peer); err != nil {
		return nil, err
	}
	conv, created, err := s.repo.GetOrCreateDirect(ctx, me, peer)
	if err != nil {
		return nil, err
	}
	if created {
		s.publish(ctx, []int64{me, peer}, Event{Type: EventConversation, ConversationID: conv.ID, Reason: ReasonCreated})
	}
	return s.detail(ctx, me, conv.ID)
}

// CreateGroup 建群，创建者为 owner。
func (s *Service) CreateGroup(ctx context.Context, me int64, title string, memberIDs []int64) (*ConversationView, error) {
	title = strings.TrimSpace(title)
	if n := utf8.RuneCountInString(title); n < 1 || n > MaxGroupTitleLen {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "群名需为 1~%d 个字符", MaxGroupTitleLen)
	}
	ids, err := normalizeIDs(memberIDs, me)
	if err != nil {
		return nil, err
	}
	if len(ids) < 1 || len(ids) > MaxGroupMembers-1 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "群成员需为 1~%d 人（不含自己）", MaxGroupMembers-1)
	}
	for _, id := range ids {
		if err := s.requireCanChat(ctx, me, id); err != nil {
			// 不透露是哪一个不满足，避免借此探测好友 / 拉黑关系。
			return nil, err
		}
	}
	conv, err := s.repo.CreateGroup(ctx, me, title, ids)
	if err != nil {
		return nil, err
	}
	s.publish(ctx, append([]int64{me}, ids...), Event{Type: EventConversation, ConversationID: conv.ID, Reason: ReasonCreated})
	return s.detail(ctx, me, conv.ID)
}

// AddMembers 群主拉人入群。
func (s *Service) AddMembers(ctx context.Context, me, convID int64, ids []int64) (*ConversationView, error) {
	conv, members, err := s.access(ctx, me, convID)
	if err != nil {
		return nil, err
	}
	if conv.Type != TypeGroup {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "单聊不能加人")
	}
	if !isOwner(members, me) {
		return nil, apperr.Errorf(apperr.CodeForbidden, "仅群主可以拉人")
	}
	norm, err := normalizeIDs(ids, me)
	if err != nil {
		return nil, err
	}
	in := map[int64]bool{}
	for _, m := range members {
		in[m.UserID] = true
	}
	var fresh []int64
	for _, id := range norm {
		if !in[id] {
			fresh = append(fresh, id)
		}
	}
	if len(norm) == 0 {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "userIds 不能为空")
	}
	if len(members)+len(fresh) > MaxGroupMembers {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "群人数不能超过 %d", MaxGroupMembers)
	}
	for _, id := range fresh {
		if err := s.requireCanChat(ctx, me, id); err != nil {
			return nil, err
		}
	}
	if len(fresh) > 0 {
		added, err := s.repo.AddMembers(ctx, convID, fresh, MaxGroupMembers)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			// 新成员收到「created」（多了一个会话），老成员收到「members_changed」。
			s.publish(ctx, added, Event{Type: EventConversation, ConversationID: convID, Reason: ReasonCreated})
			s.publish(ctx, memberIDs(members), Event{Type: EventConversation, ConversationID: convID, Reason: ReasonMembersChanged})
		}
	}
	return s.detail(ctx, me, convID)
}

// RemoveMember 退群（target==me）或群主踢人。
func (s *Service) RemoveMember(ctx context.Context, me, convID, target int64) error {
	conv, members, err := s.access(ctx, me, convID)
	if err != nil {
		return err
	}
	if conv.Type != TypeGroup {
		return apperr.Errorf(apperr.CodeValidationFailed, "单聊不能退出或移除成员")
	}
	if target != me {
		if !isOwner(members, me) {
			return apperr.Errorf(apperr.CodeForbidden, "仅群主可以移除成员")
		}
		if !isMember(members, target) {
			return apperr.Errorf(apperr.CodeNotFound, "该用户不在群里")
		}
	}
	if _, err := s.repo.RemoveMember(ctx, convID, target); err != nil {
		return err
	}
	var rest []int64
	for _, m := range members {
		if m.UserID != target {
			rest = append(rest, m.UserID)
		}
	}
	s.publish(ctx, []int64{target}, Event{Type: EventConversation, ConversationID: convID, Reason: ReasonRemoved})
	s.publish(ctx, rest, Event{Type: EventConversation, ConversationID: convID, Reason: ReasonMembersChanged})
	return nil
}

// GetConversation 返回会话详情（含成员及各自 lastReadSeq）。非成员一律 404。
func (s *Service) GetConversation(ctx context.Context, me, convID int64) (*ConversationView, error) {
	return s.detail(ctx, me, convID)
}

// ListConversations 按 (last_message_at, id) 倒序游标分页列出我的会话。
func (s *Service) ListConversations(ctx context.Context, me int64, cursor string, limit int) (*ConversationPage, error) {
	after, ok := pagination.Decode(cursor)
	if !ok {
		return nil, apperr.Errorf(apperr.CodeInvalidCursor, "游标无法解析")
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, err := s.repo.ListConversations(ctx, me, after, limit+1)
	if err != nil {
		return nil, err
	}
	page := &ConversationPage{Items: make([]ConversationView, 0, len(rows))}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.Next = pagination.Encode(pagination.Cursor{Time: last.LastMessageAt, ID: last.ID})
	}
	for _, r := range rows {
		page.Items = append(page.Items, s.summaryView(ctx, r))
	}
	return page, nil
}

// UnreadTotal 返回我所有会话的未读总数。
func (s *Service) UnreadTotal(ctx context.Context, me int64) (int64, error) {
	return s.repo.UnreadTotal(ctx, me)
}

// ---------- 消息 ----------

// Send 发送一条消息（HTTP 与 WS 共用）。
//
// 重复的 ClientMsgID 返回已有那条，且不再向任何人投递。
func (s *Service) Send(ctx context.Context, me, convID int64, in SendInput) (*MessageView, error) {
	conv, members, err := s.access(ctx, me, convID)
	if err != nil {
		return nil, err
	}
	kind, body, err := s.validateSend(me, in)
	if err != nil {
		return nil, err
	}
	if err := s.allow(ctx, SendLimitKey(me)); err != nil {
		return nil, err
	}
	if conv.Type == TypeDirect {
		// 每次发送都重新判定：好友被删 / 拉黑后立即不能发，而历史仍可读。
		for _, m := range members {
			if m.UserID != me {
				if err := s.requireCanChat(ctx, me, m.UserID); err != nil {
					return nil, err
				}
			}
		}
	}
	if kind == KindImage && s.objects != nil {
		if _, err := s.objects.Stat(ctx, in.AttachmentKey); err != nil {
			if errors.Is(err, platform.ErrObjectNotFound) {
				return nil, apperr.Errorf(apperr.CodeValidationFailed, "附件不存在，请先上传")
			}
			return nil, err
		}
	}
	msg, created, err := s.repo.AppendMessage(ctx, AppendInput{
		ConversationID: convID, SenderID: me, Kind: kind, Body: body,
		AttachmentKey: in.AttachmentKey, ClientMsgID: in.ClientMsgID, At: s.clock.Now(),
	})
	if err != nil {
		return nil, err
	}
	view := s.messageView(ctx, msg)
	if created {
		// 含发送者自己：多端同步。
		s.publish(ctx, memberIDs(members), Event{Type: EventMessage, ConversationID: convID, Message: &view})
	}
	return &view, nil
}

// History 返回 seq < beforeSeq 的消息（倒序）；beforeSeq<=0 从最新开始。
func (s *Service) History(ctx context.Context, me, convID, beforeSeq int64, limit int) ([]MessageView, error) {
	if _, _, err := s.access(ctx, me, convID); err != nil {
		return nil, err
	}
	msgs, err := s.repo.MessagesBefore(ctx, convID, beforeSeq, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	return s.messageViews(ctx, msgs), nil
}

// Sync 返回 seq > afterSeq 的消息（升序），供断线重连补发。
func (s *Service) Sync(ctx context.Context, me, convID, afterSeq int64, limit int) ([]MessageView, error) {
	if _, _, err := s.access(ctx, me, convID); err != nil {
		return nil, err
	}
	if afterSeq < 0 {
		afterSeq = 0
	}
	msgs, err := s.repo.MessagesAfter(ctx, convID, afterSeq, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	return s.messageViews(ctx, msgs), nil
}

// MarkRead 把我的已读位置推进到 seq（只前进，不超过 last_seq），返回当前位置。
// 有推进时向其他成员发 read 回执。
func (s *Service) MarkRead(ctx context.Context, me, convID, seq int64) (int64, error) {
	if seq < 0 {
		return 0, apperr.Errorf(apperr.CodeValidationFailed, "seq 非法")
	}
	_, members, err := s.access(ctx, me, convID)
	if err != nil {
		return 0, err
	}
	cur, advanced, err := s.repo.AdvanceRead(ctx, convID, me, seq)
	if err != nil {
		return 0, err
	}
	if advanced {
		var others []int64
		for _, m := range members {
			if m.UserID != me {
				others = append(others, m.UserID)
			}
		}
		s.publish(ctx, others, Event{Type: EventRead, ConversationID: convID, UserID: me, Seq: cur})
	}
	return cur, nil
}

// ---------- 图片上传 ----------

// sniffLen 是内容嗅探需要的头部字节数（http.DetectContentType 只看前 512 字节）。
const sniffLen = 512

var imageExt = map[string]string{
	"image/jpeg": "jpg",
	"image/png":  "png",
	"image/gif":  "gif",
	"image/webp": "webp",
}

// UploadAttachment 上传一张聊天图片。
//
// 只信内容嗅探，不信文件名与客户端声明的 Content-Type；体积用 LimitReader 兜底，
// 声称的 size 不可信。key 带 chat/<me>/ 前缀：图片归属靠前缀表达（无状态，
// 不在进程内记「谁传了哪个 key」），发消息时校验前缀即可防止盗用别人的图。
// ObjectStore 为 nil（功能未开启）返回 CodeNotFound。filename 仅作占位，
// 扩展名由嗅探结果决定。
func (s *Service) UploadAttachment(ctx context.Context, me int64, r io.Reader, size int64, filename string) (*UploadResult, error) {
	_ = filename
	if s.objects == nil {
		return nil, apperr.Errorf(apperr.CodeNotFound, "图片功能未开启")
	}
	if size > MaxImageBytes {
		return nil, apperr.Errorf(apperr.CodePayloadTooLarge, "图片不能超过 %dMB", MaxImageBytes>>20)
	}
	if err := s.allow(ctx, UploadLimitKey(me)); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxImageBytes+1))
	if err != nil {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "读取上传内容失败")
	}
	if len(data) > MaxImageBytes {
		return nil, apperr.Errorf(apperr.CodePayloadTooLarge, "图片不能超过 %dMB", MaxImageBytes>>20)
	}
	head := data
	if len(head) > sniffLen {
		head = head[:sniffLen]
	}
	ct := http.DetectContentType(head)
	ext, ok := imageExt[ct]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeUnsupportedMedia, "仅支持 jpeg/png/gif/webp 图片")
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	key := attachmentPrefix(me) + hex.EncodeToString(rnd[:]) + "." + ext
	if _, err := s.objects.Put(ctx, key, bytes.NewReader(data), int64(len(data)), ct); err != nil {
		return nil, err
	}
	url, err := s.objects.PresignGet(ctx, key, attachmentURLTTL)
	if err != nil {
		return nil, err
	}
	return &UploadResult{Key: key, URL: url}, nil
}

func attachmentPrefix(userID int64) string {
	return "chat/" + strconv.FormatInt(userID, 10) + "/"
}

// ---------- 内部工具 ----------

// access 校验 me 是会话成员并返回会话与成员列表。非成员（含会话不存在）一律 404，防探测。
func (s *Service) access(ctx context.Context, me, convID int64) (*Conversation, []Member, error) {
	if me <= 0 || convID <= 0 {
		return nil, nil, notFound()
	}
	members, err := s.repo.ListMembers(ctx, convID)
	if err != nil {
		return nil, nil, err
	}
	if !isMember(members, me) {
		return nil, nil, notFound()
	}
	conv, err := s.repo.GetConversation(ctx, convID)
	if err != nil {
		return nil, nil, err
	}
	return conv, members, nil
}

func (s *Service) detail(ctx context.Context, me, convID int64) (*ConversationView, error) {
	conv, members, err := s.access(ctx, me, convID)
	if err != nil {
		return nil, err
	}
	v := ConversationView{
		ID: conv.ID, Type: string(conv.Type), Title: conv.Title, OwnerID: conv.OwnerID,
		LastSeq: conv.LastSeq, LastMessageAt: conv.LastMessageAt, CreatedAt: conv.CreatedAt,
		Members: make([]MemberView, 0, len(members)),
	}
	for _, m := range members {
		v.Members = append(v.Members, MemberView{
			UserID: m.UserID, Role: string(m.Role), LastReadSeq: m.LastReadSeq, JoinedAt: m.JoinedAt,
		})
		if m.UserID == me {
			v.Unread = conv.LastSeq - m.LastReadSeq
		} else if conv.Type == TypeDirect {
			v.PeerID = m.UserID
		}
	}
	return &v, nil
}

func (s *Service) summaryView(ctx context.Context, r ConversationSummary) ConversationView {
	v := ConversationView{
		ID: r.ID, Type: string(r.Type), Title: r.Title, OwnerID: r.OwnerID,
		LastSeq: r.LastSeq, LastMessageAt: r.LastMessageAt, CreatedAt: r.CreatedAt,
		PeerID: r.PeerID, Unread: r.LastSeq - r.MyLastReadSeq,
	}
	if r.LastMessage != nil {
		mv := s.messageView(ctx, r.LastMessage)
		v.LastMessage = &mv
	}
	return v
}

func (s *Service) messageView(ctx context.Context, m *Message) MessageView {
	v := MessageView{
		ID: m.ID, ConversationID: m.ConversationID, Seq: m.Seq, SenderID: m.SenderID,
		Kind: string(m.Kind), Body: m.Body, AttachmentKey: m.AttachmentKey,
		ClientMsgID: m.ClientMsgID, CreatedAt: m.CreatedAt,
	}
	if m.Kind == KindImage && m.AttachmentKey != "" && s.objects != nil {
		url, err := s.objects.PresignGet(ctx, m.AttachmentKey, attachmentURLTTL)
		if err != nil {
			// 附件丢了不该让整页消息失败：留空 URL，客户端显示占位图。
			slog.Warn("聊天图片预签名失败", "key", m.AttachmentKey, "err", err)
		} else {
			v.AttachmentURL = url
		}
	}
	return v
}

func (s *Service) messageViews(ctx context.Context, msgs []Message) []MessageView {
	out := make([]MessageView, 0, len(msgs))
	for i := range msgs {
		out = append(out, s.messageView(ctx, &msgs[i]))
	}
	return out
}

// validateSend 校验发送入参，返回规范化后的 kind 与 body。
func (s *Service) validateSend(me int64, in SendInput) (Kind, string, error) {
	if len(in.ClientMsgID) > MaxClientMsgID {
		return "", "", apperr.Errorf(apperr.CodeValidationFailed, "clientMsgId 不能超过 %d 字节", MaxClientMsgID)
	}
	body := strings.TrimSpace(in.Body)
	switch Kind(in.Kind) {
	case KindText:
		if n := utf8.RuneCountInString(body); n < 1 || n > MaxTextLen {
			return "", "", apperr.Errorf(apperr.CodeValidationFailed, "文本需为 1~%d 个字符", MaxTextLen)
		}
		if in.AttachmentKey != "" {
			return "", "", apperr.Errorf(apperr.CodeValidationFailed, "文本消息不能带附件")
		}
		return KindText, body, nil
	case KindImage:
		// 归属靠 key 前缀；剩余部分必须是单段文件名，挡住 chat/<me>/../<他人>/x 之类的穿越写法。
		rest, ok := strings.CutPrefix(in.AttachmentKey, attachmentPrefix(me))
		if !ok || rest == "" || strings.Contains(rest, "/") || strings.Contains(rest, "..") {
			return "", "", apperr.Errorf(apperr.CodeValidationFailed, "attachmentKey 非法")
		}
		if utf8.RuneCountInString(body) > MaxCaptionLen {
			return "", "", apperr.Errorf(apperr.CodeValidationFailed, "图片附言不能超过 %d 个字符", MaxCaptionLen)
		}
		return KindImage, body, nil
	default:
		return "", "", apperr.Errorf(apperr.CodeValidationFailed, "kind 仅支持 text / image")
	}
}

// requireCanChat：不满足准入返回 CodeForbidden；判定器出错原样上抛（按 500 处理，fail-closed）。
func (s *Service) requireCanChat(ctx context.Context, a, b int64) error {
	if s.canChat == nil {
		return apperr.Errorf(apperr.CodeForbidden, "不能与该用户聊天")
	}
	ok, err := s.canChat(ctx, a, b)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.Errorf(apperr.CodeForbidden, "不能与该用户聊天")
	}
	if s.userExists != nil {
		// 放在 CanChat 之后：陌生人拿到的永远是 403，探测不出账号是否存在。
		exists, err := s.userExists(ctx, b)
		if err != nil {
			return err
		}
		if !exists {
			return apperr.Errorf(apperr.CodeNotFound, "用户不存在")
		}
	}
	return nil
}

func (s *Service) allow(ctx context.Context, key string) error {
	if s.limiter == nil {
		return nil
	}
	ok, err := s.limiter.Allow(ctx, key)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.Errorf(apperr.CodeRateLimited, "操作过于频繁，请稍后再试")
	}
	return nil
}

// publish 向 Bus 发布一条事件。消息已落库，总线故障不应让发送失败：
// 只记日志，客户端重连后靠 Sync 补齐。用 WithoutCancel 是为了不让
// 「客户端刚断开」导致已落库消息的推送被一并取消。
func (s *Service) publish(ctx context.Context, to []int64, ev Event) {
	if s.bus == nil || len(to) == 0 {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		slog.Error("聊天事件编码失败", "err", err)
		return
	}
	payload, err := json.Marshal(busPayload{To: to, Event: raw})
	if err != nil {
		slog.Error("聊天事件编码失败", "err", err)
		return
	}
	if err := s.bus.Publish(context.WithoutCancel(ctx), payload); err != nil {
		slog.Warn("聊天事件发布失败", "type", ev.Type, "err", err)
	}
}

func clampLimit(n int) int {
	if n <= 0 {
		return DefaultHistoryLimit
	}
	if n > MaxHistoryLimit {
		return MaxHistoryLimit
	}
	return n
}

// normalizeIDs 去重、剔除 self，非法 id（<=0）直接拒绝。保持首次出现的顺序。
func normalizeIDs(ids []int64, self int64) ([]int64, error) {
	seen := map[int64]bool{self: true}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "用户 id 非法")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func isMember(ms []Member, uid int64) bool {
	for _, m := range ms {
		if m.UserID == uid {
			return true
		}
	}
	return false
}

func isOwner(ms []Member, uid int64) bool {
	for _, m := range ms {
		if m.UserID == uid && m.Role == RoleOwner {
			return true
		}
	}
	return false
}

func memberIDs(ms []Member) []int64 {
	out := make([]int64, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.UserID)
	}
	return out
}
