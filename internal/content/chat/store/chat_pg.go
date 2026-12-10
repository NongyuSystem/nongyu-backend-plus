package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/pagination"
	"nongyu-backend-plus/internal/platform/pg"
)

// ChatPGRepo 是 chat.Repo 的 PostgreSQL 实现。
type ChatPGRepo struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// NewChatPGRepo 构造 PG 聊天仓储。now 可为 nil（默认 time.Now）。
func NewChatPGRepo(pool *pgxpool.Pool, now func() time.Time) *ChatPGRepo {
	if now == nil {
		now = time.Now
	}
	return &ChatPGRepo{pool: pool, nowFn: now}
}

const (
	convColumns = `id, type, title, owner_id, last_seq, last_message_at, created_at`
	msgColumns  = `id, conversation_id, seq, sender_id, kind, body, attachment_key, client_msg_id, created_at`
)

func scanConv(row pg.RowScanner) (*chat.Conversation, error) {
	var c chat.Conversation
	var typ string
	if err := row.Scan(&c.ID, &typ, &c.Title, &c.OwnerID, &c.LastSeq, &c.LastMessageAt, &c.CreatedAt); err != nil {
		return nil, err
	}
	c.Type = chat.ConversationType(typ)
	return &c, nil
}

func scanMsg(row pg.RowScanner) (*chat.Message, error) {
	var m chat.Message
	var kind string
	if err := row.Scan(&m.ID, &m.ConversationID, &m.Seq, &m.SenderID, &kind, &m.Body, &m.AttachmentKey, &m.ClientMsgID, &m.CreatedAt); err != nil {
		return nil, err
	}
	m.Kind = chat.Kind(kind)
	return &m, nil
}

// GetOrCreateDirect 幂等取得或创建单聊。依赖 uq_chat_conversations_direct_key 唯一索引保证并发只建一条。
func (r *ChatPGRepo) GetOrCreateDirect(ctx context.Context, a, b int64) (*chat.Conversation, bool, error) {
	key := directKey(a, b)
	now := r.nowFn()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, `
		INSERT INTO chat_conversations (type, direct_key, title, owner_id, last_seq, last_message_at, created_at)
		VALUES ('direct', $1, '', 0, 0, $2, $2)
		ON CONFLICT (direct_key) WHERE direct_key IS NOT NULL DO NOTHING
		RETURNING `+convColumns, key, now)
	conv, err := scanConv(row)
	if errors.Is(err, pgx.ErrNoRows) {
		conv, err = scanConv(tx.QueryRow(ctx, `
			SELECT `+convColumns+` FROM chat_conversations WHERE direct_key = $1`, key))
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, err
		}
		return conv, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO chat_members (conversation_id, user_id, role, last_read_seq, joined_at)
		VALUES ($1, $2, 'member', 0, $4), ($1, $3, 'member', 0, $4)
		ON CONFLICT DO NOTHING`, conv.ID, a, b, now); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return conv, true, nil
}

// CreateGroup 在同一事务内建群并写入群主与初始成员。
func (r *ChatPGRepo) CreateGroup(ctx context.Context, ownerID int64, title string, memberIDs []int64) (*chat.Conversation, error) {
	now := r.nowFn()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	conv, err := scanConv(tx.QueryRow(ctx, `
		INSERT INTO chat_conversations (type, direct_key, title, owner_id, last_seq, last_message_at, created_at)
		VALUES ('group', NULL, $1, $2, 0, $3, $3)
		RETURNING `+convColumns, title, ownerID, now))
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO chat_members (conversation_id, user_id, role, last_read_seq, joined_at)
		VALUES ($1, $2, 'owner', 0, $3)`, conv.ID, ownerID, now); err != nil {
		return nil, err
	}
	for _, uid := range memberIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat_members (conversation_id, user_id, role, last_read_seq, joined_at)
			VALUES ($1, $2, 'member', 0, $3)
			ON CONFLICT DO NOTHING`, conv.ID, uid, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return conv, nil
}

// GetConversation 查询会话详情。
func (r *ChatPGRepo) GetConversation(ctx context.Context, id int64) (*chat.Conversation, error) {
	conv, err := scanConv(r.pool.QueryRow(ctx, `SELECT `+convColumns+` FROM chat_conversations WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
	}
	if err != nil {
		return nil, err
	}
	return conv, nil
}

// ListMembers 按 (joined_at, user_id) 升序返回成员。
func (r *ChatPGRepo) ListMembers(ctx context.Context, convID int64) ([]chat.Member, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT conversation_id, user_id, role, last_read_seq, joined_at
		FROM chat_members
		WHERE conversation_id = $1
		ORDER BY joined_at ASC, user_id ASC`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []chat.Member
	for rows.Next() {
		var m chat.Member
		var role string
		if err := rows.Scan(&m.ConversationID, &m.UserID, &role, &m.LastReadSeq, &m.JoinedAt); err != nil {
			return nil, err
		}
		m.Role = chat.Role(role)
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddMembers 在事务里锁会话行、检查上限并插入新成员。
func (r *ChatPGRepo) AddMembers(ctx context.Context, convID int64, userIDs []int64, maxMembers int) ([]int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lastSeq int64
	if err := tx.QueryRow(ctx, `SELECT last_seq FROM chat_conversations WHERE id = $1 FOR UPDATE`, convID).Scan(&lastSeq); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
		}
		return nil, err
	}

	rows, err := tx.Query(ctx, `SELECT user_id FROM chat_members WHERE conversation_id = $1`, convID)
	if err != nil {
		return nil, err
	}
	existing := map[int64]bool{}
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return nil, err
		}
		existing[uid] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var fresh []int64
	seen := map[int64]bool{}
	for _, uid := range userIDs {
		if seen[uid] || existing[uid] {
			continue
		}
		seen[uid] = true
		fresh = append(fresh, uid)
	}
	if len(existing)+len(fresh) > maxMembers {
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "群人数不能超过 %d", maxMembers)
	}
	now := r.nowFn()
	for _, uid := range fresh {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat_members (conversation_id, user_id, role, last_read_seq, joined_at)
			VALUES ($1, $2, 'member', $3, $4)`, convID, uid, lastSeq, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return fresh, nil
}

// RemoveMember 物理移除成员；owner 退出时在同一事务里转让给加入最早的其他成员。
func (r *ChatPGRepo) RemoveMember(ctx context.Context, convID, userID int64) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM chat_conversations WHERE id = $1 FOR UPDATE`, convID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
		}
		return 0, err
	}

	var role string
	err = tx.QueryRow(ctx, `
		DELETE FROM chat_members WHERE conversation_id = $1 AND user_id = $2 RETURNING role`,
		convID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, apperr.Errorf(apperr.CodeNotFound, "成员不存在")
	}
	if err != nil {
		return 0, err
	}

	var newOwnerID int64
	if chat.Role(role) == chat.RoleOwner {
		err = tx.QueryRow(ctx, `
			SELECT user_id FROM chat_members
			WHERE conversation_id = $1
			ORDER BY joined_at ASC, user_id ASC
			LIMIT 1`, convID).Scan(&newOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			newOwnerID = 0
		} else if err != nil {
			return 0, err
		} else {
			if _, err := tx.Exec(ctx, `
				UPDATE chat_members SET role = 'owner' WHERE conversation_id = $1 AND user_id = $2`,
				convID, newOwnerID); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE chat_conversations SET owner_id = $2 WHERE id = $1`, convID, newOwnerID); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return newOwnerID, nil
}

// AppendMessage 同事务内锁会话、去重 ClientMsgID、递增 last_seq、落消息并推进发送者已读。
func (r *ChatPGRepo) AppendMessage(ctx context.Context, in chat.AppendInput) (*chat.Message, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 先锁会话行再查幂等键，避免并发同 ClientMsgID 同时穿透并空耗 last_seq。
	var exists int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM chat_conversations WHERE id = $1 FOR UPDATE`, in.ConversationID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, apperr.Errorf(apperr.CodeNotFound, "会话不存在")
		}
		return nil, false, err
	}
	var isMember int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM chat_members WHERE conversation_id = $1 AND user_id = $2`,
		in.ConversationID, in.SenderID).Scan(&isMember); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, apperr.Errorf(apperr.CodeNotFound, "发送者不是会话成员")
		}
		return nil, false, err
	}

	if in.ClientMsgID != "" {
		existing, err := scanMsg(tx.QueryRow(ctx, `
			SELECT `+msgColumns+` FROM chat_messages
			WHERE conversation_id = $1 AND sender_id = $2 AND client_msg_id = $3`,
			in.ConversationID, in.SenderID, in.ClientMsgID))
		if err == nil {
			if err := tx.Commit(ctx); err != nil {
				return nil, false, err
			}
			return existing, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
	}

	at := in.At
	if at.IsZero() {
		at = r.nowFn()
	}
	var seq int64
	if err := tx.QueryRow(ctx, `
		UPDATE chat_conversations
		SET last_seq = last_seq + 1,
		    last_message_at = GREATEST(last_message_at, $2)
		WHERE id = $1
		RETURNING last_seq`, in.ConversationID, at).Scan(&seq); err != nil {
		return nil, false, err
	}

	msg, err := scanMsg(tx.QueryRow(ctx, `
		INSERT INTO chat_messages (conversation_id, seq, sender_id, kind, body, attachment_key, client_msg_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING `+msgColumns,
		in.ConversationID, seq, in.SenderID, string(in.Kind), in.Body, in.AttachmentKey, in.ClientMsgID, at))
	if err != nil {
		return nil, false, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE chat_members SET last_read_seq = GREATEST(last_read_seq, $3)
		WHERE conversation_id = $1 AND user_id = $2`,
		in.ConversationID, in.SenderID, seq); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return msg, true, nil
}

// MessagesBefore 返回 seq < beforeSeq 的消息（seq 倒序）。
func (r *ChatPGRepo) MessagesBefore(ctx context.Context, convID, beforeSeq int64, limit int) ([]chat.Message, error) {
	b := &pg.Args{}
	sql := `SELECT ` + msgColumns + ` FROM chat_messages WHERE conversation_id = ` + b.Add(convID)
	if beforeSeq > 0 {
		sql += ` AND seq < ` + b.Add(beforeSeq)
	}
	sql += ` ORDER BY seq DESC`
	if limit > 0 {
		sql += ` LIMIT ` + b.Add(limit)
	}
	return r.queryMessages(ctx, sql, b.All()...)
}

// MessagesAfter 返回 seq > afterSeq 的消息（seq 升序）。
func (r *ChatPGRepo) MessagesAfter(ctx context.Context, convID, afterSeq int64, limit int) ([]chat.Message, error) {
	b := &pg.Args{}
	sql := `SELECT ` + msgColumns + ` FROM chat_messages WHERE conversation_id = ` + b.Add(convID) +
		` AND seq > ` + b.Add(afterSeq) + ` ORDER BY seq ASC`
	if limit > 0 {
		sql += ` LIMIT ` + b.Add(limit)
	}
	return r.queryMessages(ctx, sql, b.All()...)
}

func (r *ChatPGRepo) queryMessages(ctx context.Context, sql string, args ...any) ([]chat.Message, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []chat.Message
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// AdvanceRead 推进成员已读位置（只前进不后退，不超过 last_seq）。
func (r *ChatPGRepo) AdvanceRead(ctx context.Context, convID, userID, seq int64) (int64, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lastSeq, curRead int64
	err = tx.QueryRow(ctx, `
		SELECT c.last_seq, m.last_read_seq
		FROM chat_conversations c
		JOIN chat_members m ON m.conversation_id = c.id
		WHERE c.id = $1 AND m.user_id = $2
		FOR UPDATE OF m`, convID, userID).Scan(&lastSeq, &curRead)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, apperr.Errorf(apperr.CodeNotFound, "会话或成员不存在")
	}
	if err != nil {
		return 0, false, err
	}

	target := seq
	if target > lastSeq {
		target = lastSeq
	}
	if target <= curRead {
		if err := tx.Commit(ctx); err != nil {
			return 0, false, err
		}
		return curRead, false, nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE chat_members SET last_read_seq = $3 WHERE conversation_id = $1 AND user_id = $2`,
		convID, userID, target); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return target, true, nil
}

// ListConversations 按 (last_message_at, id) 倒序游标分页返回我的会话。
func (r *ChatPGRepo) ListConversations(ctx context.Context, userID int64, after pagination.Cursor, limit int) ([]chat.ConversationSummary, error) {
	b := &pg.Args{}
	uidArg := b.Add(userID)
	sql := `
		SELECT c.id, c.type, c.title, c.owner_id, c.last_seq, c.last_message_at, c.created_at,
		       m.last_read_seq,
		       COALESCE((SELECT p.user_id FROM chat_members p
		                 WHERE p.conversation_id = c.id AND p.user_id <> ` + uidArg + ` AND c.type = 'direct'
		                 LIMIT 1), 0) AS peer_id,
		       lm.id, lm.seq, lm.sender_id, lm.kind, lm.body, lm.attachment_key, lm.client_msg_id, lm.created_at
		FROM chat_members m
		JOIN chat_conversations c ON c.id = m.conversation_id
		LEFT JOIN chat_messages lm ON lm.conversation_id = c.id AND lm.seq = c.last_seq AND c.last_seq > 0
		WHERE m.user_id = ` + uidArg
	if !after.Zero() {
		sql += ` AND (c.last_message_at, c.id) < (` + b.Add(after.Time) + `, ` + b.Add(after.ID) + `)`
	}
	sql += ` ORDER BY c.last_message_at DESC, c.id DESC`
	if limit > 0 {
		sql += ` LIMIT ` + b.Add(limit)
	}

	rows, err := r.pool.Query(ctx, sql, b.All()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []chat.ConversationSummary
	for rows.Next() {
		var (
			s       chat.ConversationSummary
			typ     string
			msgID   *int64
			msgSeq  *int64
			sender  *int64
			kind    *string
			body    *string
			attKey  *string
			cMsgID  *string
			msgTime *time.Time
		)
		if err := rows.Scan(
			&s.ID, &typ, &s.Title, &s.OwnerID, &s.LastSeq, &s.LastMessageAt, &s.CreatedAt,
			&s.MyLastReadSeq, &s.PeerID,
			&msgID, &msgSeq, &sender, &kind, &body, &attKey, &cMsgID, &msgTime,
		); err != nil {
			return nil, err
		}
		s.Type = chat.ConversationType(typ)
		if msgID != nil {
			s.LastMessage = &chat.Message{
				ID:             *msgID,
				ConversationID: s.ID,
				Seq:            *msgSeq,
				SenderID:       *sender,
				Kind:           chat.Kind(*kind),
				Body:           *body,
				AttachmentKey:  *attKey,
				ClientMsgID:    *cMsgID,
				CreatedAt:      *msgTime,
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UnreadTotal 返回所有会话未读数之和。
func (r *ChatPGRepo) UnreadTotal(ctx context.Context, userID int64) (int64, error) {
	var total int64
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(GREATEST(c.last_seq - m.last_read_seq, 0)), 0)
		FROM chat_members m
		JOIN chat_conversations c ON c.id = m.conversation_id
		WHERE m.user_id = $1`, userID).Scan(&total)
	return total, err
}

var _ chat.Repo = (*ChatPGRepo)(nil)
