// Package friend 是「好友」域：好友申请、好友关系、拉黑。
//
// 表结构见 migrations/0019_friend_chat.sql（friend_requests / friendships / user_blocks）。
// 与聊天域**互不 import**：聊天域「能不能聊」只通过装配层注入的
// Service.CanInteract（= 互为好友且任一方向都没拉黑）向本域查询。
//
// 本包只依赖 internal/apperr、internal/platform、internal/pagination 与 gin，
// 不 import server / app / identity / 其它业务域；存储实现放本域 store/ 子包。
package friend

import "time"

// RequestStatus 是好友申请的状态，闭集与表的 CHECK 约束一致。
type RequestStatus string

const (
	// StatusPending 待处理。
	StatusPending RequestStatus = "pending"
	// StatusAccepted 已同意（同时在 friendships 落两行）。
	StatusAccepted RequestStatus = "accepted"
	// StatusRejected 已拒绝。
	StatusRejected RequestStatus = "rejected"
	// StatusCanceled 申请人撤回，或因拉黑被系统作废。
	StatusCanceled RequestStatus = "canceled"
)

// 字段长度与分页上限。
const (
	// MaxMessageRunes 是申请附言的长度上限（按 rune 计，中文一字算一个）。
	MaxMessageRunes = 100
	// DefaultPageSize 是未指定 limit 时的页大小。
	DefaultPageSize = 20
	// MaxPageSize 是单页上限。
	MaxPageSize = 100
)

// Request 是一条好友申请。
type Request struct {
	ID         int64
	FromUserID int64
	ToUserID   int64
	Message    string
	Status     RequestStatus
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Friendship 是「一侧视角」的好友关系行：UserID 的好友里有 FriendID。
// 一段关系在存储里恒为两行（A→B 与 B→A）。
type Friendship struct {
	UserID    int64
	FriendID  int64
	CreatedAt time.Time
}

// Block 是一条拉黑记录：UserID 拉黑了 BlockedID（单向记录，生效双向）。
type Block struct {
	UserID    int64
	BlockedID int64
	CreatedAt time.Time
}

// Direction 是申请列表的方向。
type Direction string

const (
	// DirIncoming 我收到的。
	DirIncoming Direction = "incoming"
	// DirOutgoing 我发出的。
	DirOutgoing Direction = "outgoing"
)

// RequestFilter 是申请列表的过滤条件。
type RequestFilter struct {
	UserID    int64
	Direction Direction
	// PendingOnly 为 true 只返回 pending；false 返回全部状态。
	PendingOnly bool
}

// PageCursor 是 (CreatedAt, ID) 倒序游标的领域表示。
// 零值表示第一页。ID 对申请是申请 id，对好友是 friend_id，对拉黑是 blocked_id。
type PageCursor struct {
	CreatedAt time.Time
	ID        int64
}

// IsZero 判断是否为首页（无游标）。
func (c PageCursor) IsZero() bool { return c.ID == 0 && c.CreatedAt.IsZero() }

// EventKind 是好友事件的种类。
type EventKind string

const (
	// EventRequestSent 发出了一条新的好友申请。
	EventRequestSent EventKind = "request_sent"
	// EventRequestAccepted 一条申请被同意（含「对向申请自动同意」）。
	EventRequestAccepted EventKind = "request_accepted"
)

// Event 是主流程成功提交后同步抛给 hook 的事件。
//
// FromUserID / ToUserID 恒为**那条申请**的发起人与接收人（accepted 事件里
// 通知的对象通常是 FromUserID：你的申请被同意了），与谁触发了动作无关。
type Event struct {
	Kind       EventKind
	FromUserID int64
	ToUserID   int64
	RequestID  int64
	Message    string
}
