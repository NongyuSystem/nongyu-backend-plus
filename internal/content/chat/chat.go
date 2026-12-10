// Package chat 是「实时聊天」业务域：单聊 / 群聊、消息持久化、已读位置、图片消息，
// 以及基于 WebSocket 的实时投递。
//
// 架构约束（README「架构约束」）：
//   - 本包只依赖 apperr / platform / pagination / gin / coder/websocket，
//     **不 import server / app / identity / friend 等其它业务域**。
//     「能不能聊」（是否好友、是否被拉黑）由装配层通过 Options.CanChat 注入；
//   - 进程**无状态**：会话、成员、消息、已读位置全在仓储里；本机内存里唯一允许
//     存在的状态是「当前进程持有的 WebSocket 连接」（Hub）。多实例之间靠 Bus
//     （生产为 Redis pub/sub）广播，因此 Service 从不直接写本地连接。
package chat

import (
	"time"
)

// ConversationType 是会话类型，闭集。
type ConversationType string

const (
	TypeDirect ConversationType = "direct"
	TypeGroup  ConversationType = "group"
)

// Role 是成员在会话里的角色，闭集。
type Role string

const (
	RoleOwner  Role = "owner"
	RoleMember Role = "member"
)

// Kind 是消息类型，闭集。
type Kind string

const (
	KindText  Kind = "text"
	KindImage Kind = "image"
)

// 业务上限。集中成常量，既是校验口径也是测试锁定点。
const (
	MaxGroupMembers  = 200  // 群总人数上限（含群主）
	MaxGroupTitleLen = 50   // 群名 rune 数上限
	MaxTextLen       = 2000 // 文本消息 rune 数上限
	MaxCaptionLen    = 200  // 图片消息附言 rune 数上限
	MaxClientMsgID   = 64   // ClientMsgID 字节数上限

	DefaultHistoryLimit = 30
	MaxHistoryLimit     = 100
	DefaultListLimit    = 20
	MaxListLimit        = 50

	// MaxImageBytes 是单张聊天图片的体积上限。
	MaxImageBytes = 5 << 20
	// attachmentURLTTL 是图片预签名 URL 的有效期。刻意取短：已签发的 URL
	// 在过期前无法回收，聊天图片又是私密内容。
	attachmentURLTTL = 5 * time.Minute
)

// Conversation 是一个会话。
//
// LastSeq 既是会话内最后一条消息的序号，也是下一条消息分配序号的计数器；
// 消息排序、游标、已读位置全部以 seq 为准，不依赖时间戳（时钟会回拨、同刻会撞）。
type Conversation struct {
	ID            int64
	Type          ConversationType
	Title         string
	OwnerID       int64
	LastSeq       int64
	LastMessageAt time.Time
	CreatedAt     time.Time
}

// Member 是会话成员。LastReadSeq 是该成员的已读位置。
type Member struct {
	ConversationID int64
	UserID         int64
	Role           Role
	LastReadSeq    int64
	JoinedAt       time.Time
}

// Message 是一条聊天消息。
type Message struct {
	ID             int64
	ConversationID int64
	Seq            int64
	SenderID       int64
	Kind           Kind
	Body           string
	AttachmentKey  string
	ClientMsgID    string
	CreatedAt      time.Time
}

// ConversationSummary 是「我的会话列表」里的一项（仓储层返回的原始形状）。
type ConversationSummary struct {
	Conversation
	// MyLastReadSeq 是请求者自己的已读位置，unread = LastSeq - MyLastReadSeq。
	MyLastReadSeq int64
	// PeerID 仅单聊有值：对方的用户 id。
	PeerID      int64
	LastMessage *Message
}

// AppendInput 是仓储追加一条消息的入参。
type AppendInput struct {
	ConversationID int64
	SenderID       int64
	Kind           Kind
	Body           string
	AttachmentKey  string
	ClientMsgID    string
	// At 是消息时间；零值时仓储用自己的时钟。
	At time.Time
}

// ---------- 对外 JSON 形状（camelCase） ----------

// MessageView 是客户端看到的消息形状。
type MessageView struct {
	ID             int64     `json:"id"`
	ConversationID int64     `json:"conversationId"`
	Seq            int64     `json:"seq"`
	SenderID       int64     `json:"senderId"`
	Kind           string    `json:"kind"`
	Body           string    `json:"body"`
	AttachmentKey  string    `json:"attachmentKey,omitempty"`
	AttachmentURL  string    `json:"attachmentUrl,omitempty"`
	ClientMsgID    string    `json:"clientMsgId,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
}

// MemberView 是成员的对外形状。
type MemberView struct {
	UserID      int64     `json:"userId"`
	Role        string    `json:"role"`
	LastReadSeq int64     `json:"lastReadSeq"`
	JoinedAt    time.Time `json:"joinedAt"`
}

// ConversationView 是会话的对外形状。列表项带 lastMessage / unread / peerId；
// 详情额外带 members。
type ConversationView struct {
	ID            int64        `json:"id"`
	Type          string       `json:"type"`
	Title         string       `json:"title"`
	OwnerID       int64        `json:"ownerId"`
	LastSeq       int64        `json:"lastSeq"`
	LastMessageAt time.Time    `json:"lastMessageAt"`
	CreatedAt     time.Time    `json:"createdAt"`
	PeerID        int64        `json:"peerId,omitempty"`
	Unread        int64        `json:"unread"`
	LastMessage   *MessageView `json:"lastMessage,omitempty"`
	Members       []MemberView `json:"members,omitempty"`
}

// ConversationPage 是会话列表的一页。
type ConversationPage struct {
	Items []ConversationView `json:"items"`
	// Next 是下一页游标；空串表示没有更多。
	Next string `json:"next,omitempty"`
}

// UploadResult 是图片上传的结果：key 用于随后发图片消息，url 是短时预览地址。
type UploadResult struct {
	Key string `json:"key"`
	URL string `json:"url"`
}

// SendInput 是发送消息的入参，HTTP 与 WS 共用。
type SendInput struct {
	Kind          string `json:"kind"`
	Body          string `json:"body"`
	AttachmentKey string `json:"attachmentKey"`
	ClientMsgID   string `json:"clientMsgId"`
}
