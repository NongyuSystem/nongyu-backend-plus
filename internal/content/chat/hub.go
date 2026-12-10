package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// HubConfig 是 Hub 的可调参数；零值字段取默认。
// 默认值即产品规格，这里开放配置主要是为了测试能把 30 分钟 / 30 秒压到毫秒级。
type HubConfig struct {
	SendQueue       int           // 每连接发送队列长度，默认 64
	MaxConnsPerUser int           // 每用户最多连接数，默认 5
	PingInterval    time.Duration // 协议层 Ping 间隔，默认 30s
	PingTimeout     time.Duration // 等 Pong 的最长时间，默认 10s
	MaxLifetime     time.Duration // 连接最长存活，默认 30min
	WriteTimeout    time.Duration // 单次写超时，默认 10s
}

func (c HubConfig) withDefaults() HubConfig {
	if c.SendQueue <= 0 {
		c.SendQueue = 64
	}
	if c.MaxConnsPerUser <= 0 {
		c.MaxConnsPerUser = 5
	}
	if c.PingInterval <= 0 {
		c.PingInterval = 30 * time.Second
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = 10 * time.Second
	}
	if c.MaxLifetime <= 0 {
		c.MaxLifetime = 30 * time.Minute
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 10 * time.Second
	}
	return c
}

// Hub 是**本进程**的 WebSocket 连接注册表：userID → 多个连接。
//
// 这是聊天域里唯一允许存在的进程内状态，而且只是「谁连在这台机器上」——
// 消息、会话、已读位置全在仓储里。Hub 订阅 Bus，对每个事件只投递给本进程持有的目标用户。
type Hub struct {
	bus Bus
	cfg HubConfig

	mu     sync.Mutex
	conns  map[int64][]*conn // 每个用户的连接，最老的在前
	closed bool
	wg     sync.WaitGroup // 每个已注册连接占一份，注销时释放
}

// NewHub 构造 Hub。bus 必填。
func NewHub(bus Bus, cfg ...HubConfig) *Hub {
	if bus == nil {
		panic("chat: NewHub 需要 Bus")
	}
	var c HubConfig
	if len(cfg) > 0 {
		c = cfg[0]
	}
	return &Hub{bus: bus, cfg: c.withDefaults(), conns: map[int64][]*conn{}}
}

// Run 订阅 Bus 并把事件分发给本进程的连接，阻塞到 ctx 结束。
func (h *Hub) Run(ctx context.Context) error {
	return h.bus.Subscribe(ctx, h.dispatch)
}

// Close 优雅关停：关闭所有连接并等待连接协程全部退出。之后不再接受新连接。
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	var all []*conn
	for _, cs := range h.conns {
		all = append(all, cs...)
	}
	h.mu.Unlock()
	for _, c := range all {
		c.kill(websocket.StatusGoingAway, "server shutdown", true)
	}
	h.wg.Wait()
}

// ConnCount 返回某用户在本进程的连接数。
func (h *Hub) ConnCount(userID int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns[userID])
}

// dispatch 处理总线上的一条 payload：只投递给本进程持有连接的目标用户。
func (h *Hub) dispatch(payload []byte) {
	var p busPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		slog.Warn("聊天总线 payload 无法解析，已丢弃", "err", err)
		return
	}
	seen := make(map[int64]bool, len(p.To))
	for _, uid := range p.To {
		if seen[uid] {
			continue
		}
		seen[uid] = true
		h.mu.Lock()
		cs := append([]*conn(nil), h.conns[uid]...)
		h.mu.Unlock()
		for _, c := range cs {
			c.offer(p.Event)
		}
	}
}

// register 登记一个新连接；Hub 已关闭返回 nil。
// 超出每用户上限时踢掉最老的连接：用户换设备 / 开新标签页时，旧连接多半已是僵尸。
func (h *Hub) register(userID int64, ws *websocket.Conn) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{
		hub: h, uid: userID, ws: ws,
		out: make(chan outItem, h.cfg.SendQueue),
		ctx: ctx, cancel: cancel,
		writerDone: make(chan struct{}), killDone: make(chan struct{}),
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return nil
	}
	var evicted []*conn
	for len(h.conns[userID]) >= h.cfg.MaxConnsPerUser {
		evicted = append(evicted, h.conns[userID][0])
		h.conns[userID] = h.conns[userID][1:]
	}
	h.conns[userID] = append(h.conns[userID], c)
	h.wg.Add(1)
	h.mu.Unlock()
	for _, old := range evicted {
		old.kill(websocket.StatusPolicyViolation, "too many connections", true)
	}
	return c
}

func (h *Hub) unregister(c *conn) {
	c.unregOnce.Do(func() {
		h.mu.Lock()
		cs := h.conns[c.uid]
		for i, x := range cs {
			if x == c {
				cs = append(cs[:i:i], cs[i+1:]...)
				break
			}
		}
		if len(cs) == 0 {
			delete(h.conns, c.uid)
		} else {
			h.conns[c.uid] = cs
		}
		h.mu.Unlock()
		h.wg.Done()
	})
}

type outItem struct {
	raw         []byte
	closeAfter  bool
	closeCode   websocket.StatusCode
	closeReason string
}

// conn 是一条已注册的连接：带缓冲发送队列 + 独立写协程。
type conn struct {
	hub *Hub
	uid int64
	ws  *websocket.Conn
	out chan outItem

	ctx    context.Context
	cancel context.CancelFunc

	killOnce   sync.Once
	killDone   chan struct{} // kill 的收尾协程结束后关闭
	unregOnce  sync.Once
	writerDone chan struct{}
}

// offer 非阻塞入队。队列满 = 慢客户端：直接断开它，
// 宁可让客户端重连后 Sync，也不能阻塞发布方（一个慢连接不能拖住整个会话的投递）。
func (c *conn) offer(raw []byte) bool {
	return c.offerItem(outItem{raw: raw})
}

func (c *conn) offerItem(item outItem) bool {
	select {
	case c.out <- item:
		return true
	default:
		c.kill(websocket.StatusPolicyViolation, "slow consumer", false)
		return false
	}
}

func (c *conn) offerJSON(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		slog.Error("聊天帧编码失败", "err", err)
		return
	}
	c.offer(raw)
}

// offerJSONAndClose 先把最后一帧发给客户端，再由写协程顺序执行优雅关闭，
// 避免与 kill 并发导致最后一帧被 Close 帧抢先截断。
func (c *conn) offerJSONAndClose(v any, code websocket.StatusCode, reason string) {
	raw, err := json.Marshal(v)
	if err != nil {
		slog.Error("聊天帧编码失败", "err", err)
		c.kill(code, reason, true)
		return
	}
	c.offerItem(outItem{
		raw:         raw,
		closeAfter:  true,
		closeCode:   code,
		closeReason: reason,
	})
}

// kill 关闭连接（幂等，且永不阻塞调用方）。graceful=true 走关闭握手并带原因码，
// 否则直接断（慢客户端不会读我们的 close 帧，握手只是白等）。
func (c *conn) kill(code websocket.StatusCode, reason string, graceful bool) {
	c.killOnce.Do(func() {
		go func() {
			defer close(c.killDone)
			if graceful {
				_ = c.ws.Close(code, reason)
			} else {
				_ = c.ws.CloseNow()
			}
			c.cancel()
		}()
	})
}

// writeLoop 是连接唯一的写者：消费发送队列，并按间隔发协议层 Ping。
// 写与 Ping 放在同一个协程里串行，避免并发写帧。
func (c *conn) writeLoop() {
	defer close(c.writerDone)
	cfg := c.hub.cfg
	tick := time.NewTicker(cfg.PingInterval)
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case item := <-c.out:
			wctx, cancel := context.WithTimeout(c.ctx, cfg.WriteTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, item.raw)
			cancel()
			if err != nil {
				c.kill(websocket.StatusInternalError, "write failed", false)
				return
			}
			if item.closeAfter {
				c.kill(item.closeCode, item.closeReason, true)
				return
			}
		case <-tick.C:
			pctx, cancel := context.WithTimeout(c.ctx, cfg.PingTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.kill(websocket.StatusPolicyViolation, "ping timeout", false)
				return
			}
		}
	}
}
