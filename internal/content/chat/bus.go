package chat

import (
	"context"
	"encoding/json"
	"sync"
)

// Bus 是跨进程的实时事件总线。生产实现是 Redis pub/sub（在别处，按此接口结构化满足）。
//
// 语义：Publish 把 payload 广播给**所有进程**（含自己）；Subscribe 阻塞直到 ctx 结束，
// 对每条收到的 payload 调用 handler。handler 不得修改 payload，且应尽快返回。
type Bus interface {
	Publish(ctx context.Context, payload []byte) error
	Subscribe(ctx context.Context, handler func(payload []byte)) error
}

// busPayload 是总线上流动的信封：服务发布一次，每个进程订阅后只投递给
// 「本进程持有连接」的 To 用户——因此多实例既不重发也不漏发。
// Event 保持原始 JSON，Hub 转发时不必再编码一次。
type busPayload struct {
	To    []int64         `json:"to"`
	Event json.RawMessage `json:"event"`
}

// Event 是服务端 → 客户端的事件信封。
//
// 不同 type 用到不同字段，其余 omitempty：
//
//	message      conversationId, message
//	read         conversationId, userId, seq
//	conversation conversationId, reason (created|members_changed|removed)
//	ack          clientMsgId, message
//	pong         （无）
type Event struct {
	Type           string       `json:"type"`
	ConversationID int64        `json:"conversationId,omitempty"`
	Message        *MessageView `json:"message,omitempty"`
	UserID         int64        `json:"userId,omitempty"`
	Seq            int64        `json:"seq,omitempty"`
	Reason         string       `json:"reason,omitempty"`
	ClientMsgID    string       `json:"clientMsgId,omitempty"`
}

// 事件类型与会话变更原因。
const (
	EventMessage      = "message"
	EventRead         = "read"
	EventConversation = "conversation"
	EventAck          = "ack"
	EventPong         = "pong"
	EventError        = "error"

	ReasonCreated        = "created"
	ReasonMembersChanged = "members_changed"
	ReasonRemoved        = "removed"
)

// errorFrame 是服务端 → 客户端的错误帧。message 在这里是字符串，
// 与 Event.Message（对象）同名不同型，故单独成型，不塞进 Event。
type errorFrame struct {
	Type        string `json:"type"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	ClientMsgID string `json:"clientMsgId,omitempty"`
}

// MemoryBus 是进程内的 Bus：Publish 同步扇出给所有 handler。
// 供未配置 Redis 的单机部署与测试使用；多实例部署必须换成跨进程实现。
type MemoryBus struct {
	mu       sync.RWMutex
	next     int
	handlers map[int]func([]byte)
}

// NewMemoryBus 构造一个空的内存总线。
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{handlers: map[int]func([]byte){}}
}

// Publish 实现 Bus：同步调用每个订阅者。
func (b *MemoryBus) Publish(_ context.Context, payload []byte) error {
	b.mu.RLock()
	hs := make([]func([]byte), 0, len(b.handlers))
	for _, h := range b.handlers {
		hs = append(hs, h)
	}
	b.mu.RUnlock()
	for _, h := range hs {
		h(payload)
	}
	return nil
}

// Subscribe 实现 Bus：登记 handler 并阻塞到 ctx 结束，结束时注销并返回 nil。
func (b *MemoryBus) Subscribe(ctx context.Context, handler func(payload []byte)) error {
	b.mu.Lock()
	id := b.next
	b.next++
	b.handlers[id] = handler
	b.mu.Unlock()

	<-ctx.Done()

	b.mu.Lock()
	delete(b.handlers, id)
	b.mu.Unlock()
	return nil
}

// Subscribers 返回当前订阅者数（测试用：等 Hub.Run 真正订阅上再发布，避免竞态丢消息）。
func (b *MemoryBus) Subscribers() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.handlers)
}

var _ Bus = (*MemoryBus)(nil)
