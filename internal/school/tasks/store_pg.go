package tasks

// Store 的 PostgreSQL 实现。
//
// 与 MemoryStore 是同一个接口的两个实现，**行为必须逐条对齐**：
// 用户态不被 sync 覆盖、空回传不清库、幂等 upsert、排序规则一致。
// 表结构见 migrations/0017_user_task_board.sql。
//
// 与内存实现的一处刻意差异：这里用 `ON CONFLICT DO UPDATE` 但**不更新
// read_at/dismissed_at 两列**——这正是「sync 不覆盖用户态」在 SQL 层的落地方式。
// 若有人日后顺手把它们加进 SET 列表，用户标记的已读会被下一次同步清掉。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore 是 Postgres 实现。
//
// pool 不得为 nil（装配层只在配了 DATABASE_URL 时构造本类型）。
type PGStore struct {
	pool  *pgxpool.Pool
	nowFn func() time.Time
}

// NewPGStore 构造 PG 存储。now 可为 nil，默认 time.Now。
func NewPGStore(pool *pgxpool.Pool, now func() time.Time) *PGStore {
	if now == nil {
		now = time.Now
	}
	return &PGStore{pool: pool, nowFn: now}
}

// Upsert 按 (user_id, task_key) 幂等写入。
//
// 关键点：**不改 READ_AT / DISMISSED_AT / FIRST_SEEN_AT**。冲突时只更新 EOL 侧
// 字段；用户态由 MarkRead/MarkDismissed/Restore 独占，首次出现时刻不该被同步改写。
//
// created/changed 的判定用一条 CTE 完成（见 upsertWithChange）：
// 在 UPDATE 之前把旧指纹取出来，与本次比较。分两次查询做不到——
// 一旦 UPDATE 执行完，旧指纹就已经被覆盖了。
func (s *PGStore) Upsert(ctx context.Context, it Item) (bool, bool, error) {
	if ctx == nil {
		return false, false, errors.New("tasks: 缺少 context")
	}
	if it.UserID == 0 || it.TaskKey == "" {
		return false, false, errors.New("tasks: Upsert 需要 userID 与 taskKey")
	}
	return s.upsertWithChange(ctx, it)
}

// upsertWithChange 是 Upsert 的实现：一次往返同时判定 created 与 changed。
//
// SQL 结构：
//   - prev CTE 在插入前抓旧指纹（此时还没有被改）；
//   - up 做 upsert 并 RETURNING (xmax = 0) 判断是 INSERT 还是 UPDATE；
//   - 外层用 IS DISTINCT FROM 比较旧指纹与本次指纹（NULL 安全）。
func (s *PGStore) upsertWithChange(ctx context.Context, it Item) (bool, bool, error) {
	fp := it.ComputeFingerprint()
	now := s.nowFn()

	const q = `
WITH prev AS (
    SELECT fingerprint FROM user_task_board
    WHERE user_id = $1 AND task_key = $2
), up AS (
    INSERT INTO user_task_board (
        user_id, task_key, class_id, task_id,
        course_name, task_name, task_type, deadline, status,
        can_submit, can_resubmit, fingerprint,
        first_seen_at, last_synced_at
    ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
    ON CONFLICT (user_id, task_key) DO UPDATE SET
        class_id       = EXCLUDED.class_id,
        task_id        = EXCLUDED.task_id,
        course_name    = EXCLUDED.course_name,
        task_name      = EXCLUDED.task_name,
        task_type      = EXCLUDED.task_type,
        deadline       = EXCLUDED.deadline,
        status         = EXCLUDED.status,
        can_submit     = EXCLUDED.can_submit,
        can_resubmit   = EXCLUDED.can_resubmit,
        fingerprint    = EXCLUDED.fingerprint,
        last_synced_at = EXCLUDED.last_synced_at
    RETURNING (xmax = 0) AS inserted, fingerprint
)
SELECT up.inserted,
       COALESCE((SELECT fingerprint FROM prev) IS DISTINCT FROM $12, true) AS changed
FROM up`

	var inserted, changed bool
	err := s.pool.QueryRow(ctx, q,
		it.UserID, it.TaskKey, it.ClassID, it.TaskID,
		it.CourseName, it.TaskName, it.TaskType, it.Deadline, it.Status,
		it.CanSubmit, it.CanResubmit, fp,
		now, now,
	).Scan(&inserted, &changed)
	if err != nil {
		return false, false, fmt.Errorf("tasks: upsert 失败：%w", err)
	}
	if inserted {
		return true, false, nil
	}
	return false, changed && fp != "", nil
}

// List 按截止升序返回；无截止排最后（Postgres 的 ASC 默认 NULLS LAST）。
func (s *PGStore) List(ctx context.Context, userID int64, includeDismissed bool) ([]Item, error) {
	if ctx == nil {
		return nil, errors.New("tasks: 缺少 context")
	}

	q := `
SELECT user_id, task_key, class_id, task_id,
       course_name, task_name, task_type, deadline, status,
       can_submit, can_resubmit, fingerprint,
       read_at, dismissed_at, first_seen_at, last_synced_at
FROM user_task_board
WHERE user_id = $1`
	if !includeDismissed {
		q += ` AND dismissed_at IS NULL`
	}
	// 排序：截止升序（NULL 最后），同截止按 task_key 稳定排序。
	// 没有第二排序键时，同截止的多条每次查询顺序可能不同，前端列表会抖动。
	q += ` ORDER BY deadline ASC NULLS LAST, task_key ASC`

	rows, err := s.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("tasks: 查询任务板失败：%w", err)
	}
	defer rows.Close()

	var out []Item
	for rows.Next() {
		var it Item
		if err := rows.Scan(
			&it.UserID, &it.TaskKey, &it.ClassID, &it.TaskID,
			&it.CourseName, &it.TaskName, &it.TaskType, &it.Deadline, &it.Status,
			&it.CanSubmit, &it.CanResubmit, &it.Fingerprint,
			&it.ReadAt, &it.DismissedAt, &it.FirstSeenAt, &it.LastSyncedAt,
		); err != nil {
			return nil, fmt.Errorf("tasks: 扫描行失败：%w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: 遍历行失败：%w", err)
	}
	return out, nil
}

// Get 取单条。
func (s *PGStore) Get(ctx context.Context, userID int64, taskKey string) (Item, error) {
	if ctx == nil {
		return Item{}, errors.New("tasks: 缺少 context")
	}
	const q = `
SELECT user_id, task_key, class_id, task_id,
       course_name, task_name, task_type, deadline, status,
       can_submit, can_resubmit, fingerprint,
       read_at, dismissed_at, first_seen_at, last_synced_at
FROM user_task_board
WHERE user_id = $1 AND task_key = $2`

	var it Item
	err := s.pool.QueryRow(ctx, q, userID, taskKey).Scan(
		&it.UserID, &it.TaskKey, &it.ClassID, &it.TaskID,
		&it.CourseName, &it.TaskName, &it.TaskType, &it.Deadline, &it.Status,
		&it.CanSubmit, &it.CanResubmit, &it.Fingerprint,
		&it.ReadAt, &it.DismissedAt, &it.FirstSeenAt, &it.LastSyncedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		return Item{}, fmt.Errorf("tasks: 查询单条失败：%w", err)
	}
	return it, nil
}

// MarkRead 只写 read_at。已读的行不重复计数（保持与内存实现一致的幂等语义）。
func (s *PGStore) MarkRead(ctx context.Context, userID int64, taskKeys []string, at time.Time) (int, error) {
	const q = `
UPDATE user_task_board
SET read_at = $3
WHERE user_id = $1 AND task_key = ANY($2) AND read_at IS NULL`
	tag, err := s.pool.Exec(ctx, q, userID, taskKeys, at)
	if err != nil {
		return 0, fmt.Errorf("tasks: 标记已读失败：%w", err)
	}
	return int(tag.RowsAffected()), nil
}

// MarkDismissed 只写 dismissed_at（并顺带补 read_at）。
func (s *PGStore) MarkDismissed(ctx context.Context, userID int64, taskKeys []string, at time.Time) (int, error) {
	const q = `
UPDATE user_task_board
SET dismissed_at = $3,
    read_at = COALESCE(read_at, $3)
WHERE user_id = $1 AND task_key = ANY($2) AND dismissed_at IS NULL`
	tag, err := s.pool.Exec(ctx, q, userID, taskKeys, at)
	if err != nil {
		return 0, fmt.Errorf("tasks: 标记忽略失败：%w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Restore 清空用户态。
func (s *PGStore) Restore(ctx context.Context, userID int64, taskKeys []string) (int, error) {
	const q = `
UPDATE user_task_board
SET read_at = NULL, dismissed_at = NULL
WHERE user_id = $1 AND task_key = ANY($2)
  AND (read_at IS NOT NULL OR dismissed_at IS NOT NULL)`
	tag, err := s.pool.Exec(ctx, q, userID, taskKeys)
	if err != nil {
		return 0, fmt.Errorf("tasks: 恢复失败：%w", err)
	}
	return int(tag.RowsAffected()), nil
}

// SyncState 读水位；无记录返回零值（不是错误）。
func (s *PGStore) SyncState(ctx context.Context, userID int64) (SyncState, error) {
	const q = `
SELECT last_sync_at, last_recipe_at, consecutive_miss
FROM user_task_sync_state WHERE user_id = $1`
	var st SyncState
	st.UserID = userID
	err := s.pool.QueryRow(ctx, q, userID).Scan(&st.LastSyncAt, &st.LastRecipeAt, &st.ConsecutiveMiss)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return st, nil // 从未同步：零值
		}
		return SyncState{}, fmt.Errorf("tasks: 读同步水位失败：%w", err)
	}
	return st, nil
}

// SaveSyncState 写水位（upsert）。
func (s *PGStore) SaveSyncState(ctx context.Context, st SyncState) error {
	if st.UserID == 0 {
		return errors.New("tasks: SaveSyncState 需要 userID")
	}
	const q = `
INSERT INTO user_task_sync_state (user_id, last_sync_at, last_recipe_at, consecutive_miss)
VALUES ($1,$2,$3,$4)
ON CONFLICT (user_id) DO UPDATE SET
    last_sync_at     = COALESCE(EXCLUDED.last_sync_at, user_task_sync_state.last_sync_at),
    last_recipe_at   = COALESCE(EXCLUDED.last_recipe_at, user_task_sync_state.last_recipe_at),
    consecutive_miss = EXCLUDED.consecutive_miss`
	_, err := s.pool.Exec(ctx, q, st.UserID, st.LastSyncAt, st.LastRecipeAt, st.ConsecutiveMiss)
	if err != nil {
		return fmt.Errorf("tasks: 写同步水位失败：%w", err)
	}
	return nil
}

// ── 推送设备（P3）──────────────────────────────────────────

// UpsertDevice 按 token 注册或改绑。
//
// ON CONFLICT (token) ——注意冲突键是 token 而非 (user_id, token)。
// 换账号登录时把 user_id 覆盖成新值，并重新启用：
// 这样同一个物理设备永远只有一行，旧账号不会继续收到推送。
func (s *PGStore) UpsertDevice(ctx context.Context, d Device) error {
	if d.Token == "" {
		return errors.New("tasks: UpsertDevice 需要 token")
	}
	const q = `
INSERT INTO push_devices (user_id, platform, token, apns_env, device_id, enabled, last_seen_at)
VALUES ($1,$2,$3,$4,$5,true,now())
ON CONFLICT (token) DO UPDATE SET
    user_id      = EXCLUDED.user_id,
    platform     = EXCLUDED.platform,
    apns_env     = EXCLUDED.apns_env,
    device_id    = EXCLUDED.device_id,
    enabled      = true,
    last_seen_at = now()`
	// apns_env 对 Android 是 NULL（迁移里允许 NULL）
	var apnsEnv *string
	if d.APNSEnv != "" {
		v := d.APNSEnv
		apnsEnv = &v
	}
	_, err := s.pool.Exec(ctx, q, d.UserID, d.Platform, d.Token, apnsEnv, d.DeviceID)
	if err != nil {
		return fmt.Errorf("tasks: 注册设备失败：%w", err)
	}
	return nil
}

// ListDevices 返回某用户已启用的令牌。
func (s *PGStore) ListDevices(ctx context.Context, userID int64) ([]Device, error) {
	const q = `
SELECT id, user_id, platform, token, COALESCE(apns_env, ''), device_id, enabled, last_seen_at
FROM push_devices
WHERE user_id = $1 AND enabled
ORDER BY token`
	rows, err := s.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("tasks: 查询设备失败：%w", err)
	}
	defer rows.Close()

	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.UserID, &d.Platform, &d.Token, &d.APNSEnv,
			&d.DeviceID, &d.Enabled, &d.LastSeenAt); err != nil {
			return nil, fmt.Errorf("tasks: 扫描设备行失败：%w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: 遍历设备行失败：%w", err)
	}
	return out, nil
}

// DisableDevicesByDeviceID 按业务设备号禁用（登出时调用）。
func (s *PGStore) DisableDevicesByDeviceID(ctx context.Context, userID int64, deviceID string) (int, error) {
	if deviceID == "" {
		return 0, nil
	}
	const q = `
UPDATE push_devices SET enabled = false
WHERE user_id = $1 AND device_id = $2 AND enabled`
	tag, err := s.pool.Exec(ctx, q, userID, deviceID)
	if err != nil {
		return 0, fmt.Errorf("tasks: 按设备号禁用失败：%w", err)
	}
	return int(tag.RowsAffected()), nil
}

// DisableDeviceByToken 按 token 禁用单台（平台回执 token 失效时调用）。
func (s *PGStore) DisableDeviceByToken(ctx context.Context, token string) error {
	const q = `UPDATE push_devices SET enabled = false WHERE token = $1`
	if _, err := s.pool.Exec(ctx, q, token); err != nil {
		return fmt.Errorf("tasks: 按 token 禁用失败：%w", err)
	}
	return nil
}
