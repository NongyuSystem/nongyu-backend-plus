package tasks

import (
	"context"
	"time"
)

// Store 是任务板的持久化契约。
//
// 与仓库既有约定一致：配了 DATABASE_URL 走 PG（store_pg.go），
// 否则走内存（store_memory.go）。两实现必须行为一致，
// 由同一套契约测试（store_test.go）锁住。
//
// 所有方法都接受 userID：任务板是按用户隔离的数据，
// 不做「全局共享」——同一台设备换账号后不应看到上一个人的作业。
type Store interface {
	// Upsert 按 (userID, taskKey) 幂等写入一条。
	//
	// 返回值说明这次写入的性质：
	//   - created=true：该 taskKey 首次出现（新任务）
	//   - created=false, changed=true：已存在但指纹变了（改截止/状态变化）
	//   - created=false, changed=false：完全没变
	//
	// **不覆盖用户态**：即使传进来的 Item 带了 ReadAt/DismissedAt，
	// 实现也必须忽略它们（用户态只归 MarkRead/MarkDismissed 管）。
	Upsert(ctx context.Context, it Item) (created, changed bool, err error)

	// List 返回某用户的任务板，按截止时间升序（无截止的排最后）。
	//
	// includeDismissed=false 时过滤掉被用户忽略的条目。
	List(ctx context.Context, userID int64, includeDismissed bool) ([]Item, error)

	// Get 取单条；不存在时返回 ErrNotFound。
	Get(ctx context.Context, userID int64, taskKey string) (Item, error)

	// MarkRead 标记已读。只写 ReadAt，不碰任何 EOL 侧字段。
	MarkRead(ctx context.Context, userID int64, taskKeys []string, at time.Time) (affected int, err error)

	// MarkDismissed 标记忽略（用户不想再看到它）。
	MarkDismissed(ctx context.Context, userID int64, taskKeys []string, at time.Time) (affected int, err error)

	// Restore 取消已读与忽略，把条目恢复成「新任务」。
	Restore(ctx context.Context, userID int64, taskKeys []string) (affected int, err error)

	// SyncState 读同步水位；没有记录时返回零值（不是错误）。
	SyncState(ctx context.Context, userID int64) (SyncState, error)

	// SaveSyncState 写同步水位。
	SaveSyncState(ctx context.Context, st SyncState) error

	// ── 推送设备（P3）──────────────────────────────────────

	// UpsertDevice 按 token 注册或改绑设备。
	//
	// **按 token 唯一，不是按 (user_id, token)**：同一台设备换账号登录时
	// 必须把 token 改绑到新用户，否则旧用户登出后仍能收到新用户的推送
	// （信息泄漏）。实现必须做到「同一个 token 只有一行」。
	UpsertDevice(ctx context.Context, d Device) error

	// ListDevices 返回某用户所有**已启用**的设备令牌。
	ListDevices(ctx context.Context, userID int64) ([]Device, error)

	// DisableDevicesByDeviceID 按业务设备号禁用令牌。
	//
	// 登出时调用：不这么做，推送会变成「已登出用户仍被提醒」的泄漏渠道。
	DisableDevicesByDeviceID(ctx context.Context, userID int64, deviceID string) (int, error)

	// DisableDeviceByToken 按 token 禁用单台（例如平台回执「该 token 已失效」）。
	DisableDeviceByToken(ctx context.Context, token string) error
}
