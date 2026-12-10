package store

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/pagination"
)

// ChatMemoryRepo 是 chat.Repo 的内存实现。
//
// 所有「读-改-写」操作（seq 分配、人数上限、单聊幂等创建、owner 转让、
// 幂等去重）都在同一把互斥锁 mu 内原子完成，语义与 ChatPGRepo 的事务一致。
type ChatMemoryRepo struct {
	mu          sync.RWMutex
	nextConvID  int64
	nextMsgID   int64
	convs       map[int64]*chat.Conversation
	directIdx   map[string]int64                 // "<min>:<max>" -> convID
	members     map[int64]map[int64]*chat.Member // convID -> userID -> Member
	messages    map[int64][]*chat.Message        // convID -> 按 seq 升序追加
	clientMsgIx map[string]*chat.Message         // "<convID>:<senderID>:<clientMsgID>" -> Message
	nowFn       func() time.Time
}

// NewChatMemoryRepo 构造内存聊天仓储。now 可为 nil（默认 time.Now）。
func NewChatMemoryRepo(now func() time.Time) *ChatMemoryRepo {
	if now == nil {
		now = time.Now
	}
	return &ChatMemoryRepo{
		convs:       map[int64]*chat.Conversation{},
		directIdx:   map[string]int64{},
		members:     map[int64]map[int64]*chat.Member{},
		messages:    map[int64][]*chat.Message{},
		clientMsgIx: map[string]*chat.Message{},
		nowFn:       now,
	}
}

func directKey(a, b int64) string {
	if a > b {
		a, b = b, a
	}
	return fmt.Sprintf("%d:%d", a, b)
}

func clientMsgKey(convID, senderID int64, clientMsgID string) string {
	return fmt.Sprintf("%d:%d:%s", convID, senderID, clientMsgID)
}

// GetOrCreateDirect 幂等取得或创建 a、b 的单聊。
func (r *ChatMemoryRepo) GetOrCreateDirect(_ context.Context, a, b int64) (*chat.Conversation, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := directKey(a, b)
	if id, ok := r.directIdx[key]; ok {
		return cloneConv(r.convs[id]), false, nil
	}

	now := r.nowFn()
	r.nextConvID++
	conv := &chat.Conversation{
		ID:            r.nextConvID,
		Type:          chat.TypeDirect,
		LastMessageAt: now,
		CreatedAt:     now,
	}
	r.convs[conv.ID] = conv
	r.directIdx[key] = conv.ID
	r.members[conv.ID] = map[int64]*chat.Member{
		a: {ConversationID: conv.ID, UserID: a, Role: chat.RoleMember, JoinedAt: now},
		b: {ConversationID: conv.ID, UserID: b, Role: chat.RoleMember, JoinedAt: now},
	}
	return cloneConv(conv), true, nil
}

// CreateGroup 建群，ownerID 为群主，memberIDs 为普通成员。
func (r *ChatMemoryRepo) CreateGroup(_ context.Context, ownerID int64, title string, memberIDs []int64) (*chat.Conversation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFn()
	r.nextConvID++
	conv := &chat.Conversation{
		ID:            r.nextConvID,
		Type:          chat.TypeGroup,
		Title:         title,
		OwnerID:       ownerID,
		LastMessageAt: now,
		CreatedAt:     now,
	}
	r.convs[conv.ID] = conv
	ms := map[int64]*chat.Member{
		ownerID: {ConversationID: conv.ID, UserID: ownerID, Role: chat.RoleOwner, JoinedAt: now},
	}
	for _, uid := range memberIDs {
		ms[uid] = &chat.Member{ConversationID: conv.ID, UserID: uid, Role: chat.RoleMember, JoinedAt: now}
	}
	r.members[conv.ID] = ms
	return cloneConv(conv), nil
}

// GetConversation 查询会话详情。
func (r *ChatMemoryRepo) GetConversation(_ context.Context, id int64) (*chat.Conversation, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	conv, ok := r.convs[id]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	return cloneConv(conv), nil
}

// ListMembers 按 (joined_at, user_id) 升序返回成员。
func (r *ChatMemoryRepo) ListMembers(_ context.Context, convID int64) ([]chat.Member, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ms := r.members[convID]
	out := make([]chat.Member, 0, len(ms))
	for _, m := range ms {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].JoinedAt.Equal(out[j].JoinedAt) {
			return out[i].JoinedAt.Before(out[j].JoinedAt)
		}
		return out[i].UserID < out[j].UserID
	})
	return out, nil
}

// AddMembers 原子加人，超 maxMembers 回滚返回 CodeValidationFailed。
func (r *ChatMemoryRepo) AddMembers(_ context.Context, convID int64, userIDs []int64, maxMembers int) ([]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	conv, ok := r.convs[convID]
	if !ok {
		return nil, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	ms := r.members[convID]
	var fresh []int64
	seen := map[int64]bool{}
	for _, uid := range userIDs {
		if seen[uid] || ms[uid] != nil {
			continue
		}
		seen[uid] = true
		fresh = append(fresh, uid)
	}
	if len(ms)+len(fresh) > maxMembers {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "群人数不能超过 %d", maxMembers)
	}
	now := r.nowFn()
	for _, uid := range fresh {
		// 新成员入群前的历史不算未读，last_read_seq 置为当前 last_seq。
		ms[uid] = &chat.Member{
			ConversationID: convID,
			UserID:         uid,
			Role:           chat.RoleMember,
			LastReadSeq:    conv.LastSeq,
			JoinedAt:       now,
		}
	}
	return fresh, nil
}

// RemoveMember 物理移除成员；owner 退出时所有权转给加入最早的其他成员。
func (r *ChatMemoryRepo) RemoveMember(_ context.Context, convID, userID int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	conv, ok := r.convs[convID]
	if !ok {
		return 0, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	ms := r.members[convID]
	target, ok := ms[userID]
	if !ok {
		return 0, apperr.Errorf(apperr.CodeNotFound, "成员不存在")
	}
	wasOwner := target.Role == chat.RoleOwner
	delete(ms, userID)

	if !wasOwner {
		return 0, nil
	}
	if len(ms) == 0 {
		conv.OwnerID = 0
		return 0, nil
	}
	var earliest *chat.Member
	for _, m := range ms {
		if earliest == nil ||
			m.JoinedAt.Before(earliest.JoinedAt) ||
			(m.JoinedAt.Equal(earliest.JoinedAt) && m.UserID < earliest.UserID) {
			earliest = m
		}
	}
	earliest.Role = chat.RoleOwner
	conv.OwnerID = earliest.UserID
	return earliest.UserID, nil
}

// AppendMessage 同锁分配 seq、落消息、推进发送者 last_read_seq。
func (r *ChatMemoryRepo) AppendMessage(_ context.Context, in chat.AppendInput) (*chat.Message, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	conv, ok := r.convs[in.ConversationID]
	if !ok {
		return nil, false, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	sender, ok := r.members[in.ConversationID][in.SenderID]
	if !ok {
		return nil, false, apperr.Errorf(apperr.CodeNotFound, "发送者不是会话成员")
	}
	if in.ClientMsgID != "" {
		if existing, ok := r.clientMsgIx[clientMsgKey(in.ConversationID, in.SenderID, in.ClientMsgID)]; ok {
			return cloneMsg(existing), false, nil
		}
	}

	at := in.At
	if at.IsZero() {
		at = r.nowFn()
	}
	conv.LastSeq++
	if at.After(conv.LastMessageAt) {
		conv.LastMessageAt = at
	}
	r.nextMsgID++
	msg := &chat.Message{
		ID:             r.nextMsgID,
		ConversationID: in.ConversationID,
		Seq:            conv.LastSeq,
		SenderID:       in.SenderID,
		Kind:           in.Kind,
		Body:           in.Body,
		AttachmentKey:  in.AttachmentKey,
		ClientMsgID:    in.ClientMsgID,
		CreatedAt:      at,
	}
	r.messages[in.ConversationID] = append(r.messages[in.ConversationID], msg)
	if in.ClientMsgID != "" {
		r.clientMsgIx[clientMsgKey(in.ConversationID, in.SenderID, in.ClientMsgID)] = msg
	}
	if sender.LastReadSeq < msg.Seq {
		sender.LastReadSeq = msg.Seq
	}
	return cloneMsg(msg), true, nil
}

// MessagesBefore 返回 seq < beforeSeq 的消息，seq 倒序。
func (r *ChatMemoryRepo) MessagesBefore(_ context.Context, convID, beforeSeq int64, limit int) ([]chat.Message, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	all := r.messages[convID]
	out := make([]chat.Message, 0, minInt(limit, len(all)))
	for i := len(all) - 1; i >= 0; i-- {
		m := all[i]
		if beforeSeq > 0 && m.Seq >= beforeSeq {
			continue
		}
		out = append(out, *m)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// MessagesAfter 返回 seq > afterSeq 的消息，seq 升序。
func (r *ChatMemoryRepo) MessagesAfter(_ context.Context, convID, afterSeq int64, limit int) ([]chat.Message, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	all := r.messages[convID]
	out := make([]chat.Message, 0, minInt(limit, len(all)))
	for _, m := range all {
		if m.Seq <= afterSeq {
			continue
		}
		out = append(out, *m)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// AdvanceRead 推进成员已读位置（只前进，不超过 last_seq）。
func (r *ChatMemoryRepo) AdvanceRead(_ context.Context, convID, userID, seq int64) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	conv, ok := r.convs[convID]
	if !ok {
		return 0, false, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	m, ok := r.members[convID][userID]
	if !ok {
		return 0, false, apperr.Errorf(apperr.CodeNotFound, "成员不存在")
	}
	target := seq
	if target > conv.LastSeq {
		target = conv.LastSeq
	}
	if target <= m.LastReadSeq {
		return m.LastReadSeq, false, nil
	}
	m.LastReadSeq = target
	return m.LastReadSeq, true, nil
}

// ListConversations 按 (last_message_at, id) 倒序返回我的会话。
func (r *ChatMemoryRepo) ListConversations(_ context.Context, userID int64, after pagination.Cursor, limit int) ([]chat.ConversationSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]chat.ConversationSummary, 0)
	for convID, ms := range r.members {
		me, ok := ms[userID]
		if !ok {
			continue
		}
		conv := r.convs[convID]
		if !after.Zero() && !beforeConvCursor(conv, after) {
			continue
		}
		sum := chat.ConversationSummary{
			Conversation:  *conv,
			MyLastReadSeq: me.LastReadSeq,
		}
		if conv.Type == chat.TypeDirect {
			for uid := range ms {
				if uid != userID {
					sum.PeerID = uid
					break
				}
			}
		}
		if msgs := r.messages[convID]; len(msgs) > 0 {
			sum.LastMessage = cloneMsg(msgs[len(msgs)-1])
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastMessageAt.Equal(out[j].LastMessageAt) {
			return out[i].LastMessageAt.After(out[j].LastMessageAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UnreadTotal 返回所有会话未读数之和。
func (r *ChatMemoryRepo) UnreadTotal(_ context.Context, userID int64) (int64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var total int64
	for convID, ms := range r.members {
		me, ok := ms[userID]
		if !ok {
			continue
		}
		conv := r.convs[convID]
		if diff := conv.LastSeq - me.LastReadSeq; diff > 0 {
			total += diff
		}
	}
	return total, nil
}

func beforeConvCursor(c *chat.Conversation, after pagination.Cursor) bool {
	if c.LastMessageAt.Before(after.Time) {
		return true
	}
	if c.LastMessageAt.Equal(after.Time) {
		return c.ID < after.ID
	}
	return false
}

func cloneConv(c *chat.Conversation) *chat.Conversation {
	cp := *c
	return &cp
}

func cloneMsg(m *chat.Message) *chat.Message {
	cp := *m
	return &cp
}

func minInt(a, b int) int {
	if a <= 0 || b < a {
		return b
	}
	return a
}

var _ chat.Repo = (*ChatMemoryRepo)(nil)
