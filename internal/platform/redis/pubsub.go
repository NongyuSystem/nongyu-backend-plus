package redis

// PubSubBus 是「跨进程广播」的 Redis Pub/Sub 实现。
//
// 它不 import 任何业务域：聊天域在自己包里定义 Bus 接口
//
//	Publish(ctx, payload []byte) error
//	Subscribe(ctx, handler func(payload []byte)) error
//
// 本类型靠**方法签名结构化满足**它，从而 platform 保持在最底层、
// 业务域也不必 import platform/redis（README 架构约束第 2、4 条）。
//
// 语义要点（写下来，免得以后误当成可靠队列用）：
//   - Pub/Sub 是 at-most-once：订阅者掉线期间的消息不会补发。聊天域对此的兜底是
//     「消息先落库、实时只是通知」，客户端重连后按 seq 走 Sync 补齐，因此丢一次推送
//     只会让消息晚到，不会丢消息。
//   - 发布者自己的进程也会收到自己发布的消息（Redis 不区分），聊天域据此只走总线、
//     不直接写本地连接，保证单进程与多进程行为一致。
//   - 与 RedisTicketStore 不同，这里**不**设短超时的 ReadTimeout：订阅连接是长连接，
//     空闲读等待是常态；只给拨号与写入设上限。

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultBusChannel 是未显式指定时的频道名后缀；实际频道 = Prefix + 后缀。
const DefaultBusChannel = "chat:events"

// PubSubBus 是基于 Redis Pub/Sub 的广播总线。
type PubSubBus struct {
	client  *redis.Client
	channel string
}

// NewPubSubBus 构造总线。channel 为空时用 Prefix+DefaultBusChannel。
//
// 连通性由调用方用 Ping 探测（失败即拒绝装配，避免带着坏依赖上线）。
func NewPubSubBus(opts RedisOptions, channel string) (*PubSubBus, error) {
	if opts.Addr == "" {
		return nil, fmt.Errorf("platform: PubSubBus 需要 Addr")
	}
	if opts.Prefix == "" {
		opts.Prefix = "nongyu:"
	}
	if channel == "" {
		channel = DefaultBusChannel
	}
	client := redis.NewClient(&redis.Options{
		Addr:     opts.Addr,
		Password: opts.Password,
		DB:       opts.DB,
		// 发布走请求路径，必须快速失败，坏依赖不能把发消息拖到秒级。
		MaxRetries:   1,
		DialTimeout:  500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond,
		PoolTimeout:  500 * time.Millisecond,
		// ReadTimeout 保持 go-redis 默认：订阅通道的空闲读由库内部按心跳处理，
		// 这里不把它压到 500ms，否则安静的夜里订阅会被反复误判为断线。
	})
	return &PubSubBus{client: client, channel: opts.Prefix + channel}, nil
}

// Ping 验证连通性，供装配层在启动期探测。
func (b *PubSubBus) Ping(ctx context.Context) error {
	return b.client.Ping(ctx).Err()
}

// Publish 向频道广播一条消息。
func (b *PubSubBus) Publish(ctx context.Context, payload []byte) error {
	return b.client.Publish(ctx, b.channel, payload).Err()
}

// Subscribe 订阅频道并对每条消息调用 handler，阻塞直到 ctx 结束。
//
// handler 在订阅协程里**串行**调用，必须快速返回（聊天域的实现只是把事件
// 投进每个连接的缓冲队列，满了就断开慢客户端，不会阻塞在这里）。
// 底层连接断开时 go-redis 会自动重连并重新订阅，所以这里不自己写重连循环。
func (b *PubSubBus) Subscribe(ctx context.Context, handler func(payload []byte)) error {
	ps := b.client.Subscribe(ctx, b.channel)
	defer ps.Close()

	// 先等订阅确认：否则调用方 Subscribe 返回前发布的消息可能丢（竞态窗口）。
	if _, err := ps.Receive(ctx); err != nil {
		return fmt.Errorf("platform: 订阅 %s 失败：%w", b.channel, err)
	}
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m, ok := <-ch:
			if !ok {
				return nil
			}
			handler([]byte(m.Payload))
		}
	}
}

// Close 关闭底层连接池。
func (b *PubSubBus) Close() error { return b.client.Close() }
