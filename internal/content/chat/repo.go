package chat

import (
	"context"

	"nongyu-backend-plus/internal/pagination"
)

// Repo 是聊天域的仓储接口。内存与 PostgreSQL 各一个实现（见 chat/store）。
//
// 约定：
//   - 「不存在」一律返回 apperr.CodeNotFound；
//   - 授权（谁能看 / 谁能改）由 Service 判定，仓储只保证**原子性**：
//     seq 分配、人数上限、幂等创建、owner 转让这些「读-改-写」必须在一个事务 / 一把锁里完成，
//     放在 Service 里先查后写在并发下会放过两条。
type Repo interface {
	// GetOrCreateDirect 幂等地取得 a、b 之间唯一的单聊（direct_key = "<小id>:<大id>"）。
	// created=true 表示本次调用新建了它；并发调用只会有一个得到 true。
	GetOrCreateDirect(ctx context.Context, a, b int64) (conv *Conversation, created bool, err error)

	// CreateGroup 建群：ownerID 为 owner，memberIDs 为普通成员（调用方已去重、剔除 owner）。
	CreateGroup(ctx context.Context, ownerID int64, title string, memberIDs []int64) (*Conversation, error)

	GetConversation(ctx context.Context, id int64) (*Conversation, error)

	// ListMembers 按 (joined_at, user_id) 升序返回成员。
	ListMembers(ctx context.Context, convID int64) ([]Member, error)

	// AddMembers 原子地加人：已在群的忽略，返回**实际新增**的 id；
	// 加完后总人数超过 maxMembers 则整体回滚并返回 CodeValidationFailed。
	// 新成员的 last_read_seq 置为当前 last_seq（入群前的历史不算未读）。
	AddMembers(ctx context.Context, convID int64, userIDs []int64, maxMembers int) ([]int64, error)

	// RemoveMember 物理删除成员行；若被删的是 owner，则所有权转给
	// 「加入最早的其他成员」并返回其 id，没有其他成员时返回 0（会话保留但无人可访问）。
	// 成员不存在返回 CodeNotFound。
	RemoveMember(ctx context.Context, convID, userID int64) (newOwnerID int64, err error)

	// AppendMessage 在**同一事务**里：分配会话内下一个 seq、落消息、
	// 把发送者的 last_read_seq 推进到该 seq。发送者不是成员返回 CodeNotFound。
	// ClientMsgID 非空且同 (会话,发送者,ClientMsgID) 已存在时，返回已有那条且 created=false
	// （且不消耗 seq）。
	AppendMessage(ctx context.Context, in AppendInput) (msg *Message, created bool, err error)

	// MessagesBefore 返回 seq < beforeSeq 的消息，seq 倒序；beforeSeq<=0 表示从最新开始。
	MessagesBefore(ctx context.Context, convID, beforeSeq int64, limit int) ([]Message, error)
	// MessagesAfter 返回 seq > afterSeq 的消息，seq 升序。
	MessagesAfter(ctx context.Context, convID, afterSeq int64, limit int) ([]Message, error)

	// AdvanceRead 只前进不后退：seq 超过会话 last_seq 时按 last_seq 截断。
	// 返回成员当前的已读位置，以及本次是否真的推进了。
	AdvanceRead(ctx context.Context, convID, userID, seq int64) (cur int64, advanced bool, err error)

	// ListConversations 按 (last_message_at, id) 倒序返回我的会话；
	// after 非零时只返回严格排在它之后的。调用方要「多取一条」判断是否还有下一页。
	ListConversations(ctx context.Context, userID int64, after pagination.Cursor, limit int) ([]ConversationSummary, error)

	// UnreadTotal 返回我所有会话未读数之和。
	UnreadTotal(ctx context.Context, userID int64) (int64, error)
}
