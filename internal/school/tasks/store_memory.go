package tasks

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// ErrNotFound 表示任务板里没有这条记录。
//
// 单独定义一个 sentinel 而不是用字符串比较：handler 要据此回 404，
// 用字符串会让「错误文案改一个字」变成接口行为变更。
var ErrNotFound = errors.New("tasks: 任务不存在")

// errNilContext 只是防御——所有方法都要求 ctx，但内存实现其实不消费它。
var errNilContext = errors.New("tasks: 缺少 context")

// MemoryStore 是进程内实现，仅本地开发与测试使用。
//
// 为什么要有它：P0 的目标是先把「判新逻辑」锁死，而它不依赖网关票、
// 不依赖 Postgres。有了 MemoryStore，契约测试可以裸跑 `go test ./internal/school/tasks/`。
//
// 并发：全部方法走 RWMutex。任务板是「一人一板」，冲突极低，
// 用一把锁比按 userID 分片更简单且不易错。
type MemoryStore struct {
	mu     sync.RWMutex
	items  map[int64]map[string]Item // userID → taskKey → Item
	states map[int64]SyncState

	// now 让测试能注入固定时钟；为 nil 时用 time.Now。
	now func() time.Time
}

// NewMemoryStore 构造内存实现。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		items:  make(map[int64]map[string]Item),
		states: make(map[int64]SyncState),
	}
}

// WithClock 注入时钟（测试用）。返回自身便于链式构造。
func (s *MemoryStore) WithClock(now func() time.Time) *MemoryStore {
	s.now = now
	return s
}

func (s *MemoryStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Upsert 幂等写入，且**不覆盖用户态**。
func (s *MemoryStore) Upsert(ctx context.Context, it Item) (bool, bool, error) {
	if ctx == nil {
		return false, false, errNilContext
	}
	if it.UserID == 0 || it.TaskKey == "" {
		return false, false, errors.New("tasks: Upsert 需要 userID 与 taskKey")
	}

	// 指纹由服务端重算，不信任调用方传进来的值——
	// 否则客户端改一个字段却传旧指纹，就能绕过变更检测。
	fp := it.ComputeFingerprint()
	it.Fingerprint = fp

	s.mu.Lock()
	defer s.mu.Unlock()

	board, ok := s.items[it.UserID]
	if !ok {
		board = make(map[string]Item)
		s.items[it.UserID] = board
	}

	prev, exists := board[it.TaskKey]
	if !exists {
		// 新任务：首次出现时刻由服务端盖章。
		if it.FirstSeenAt.IsZero() {
			it.FirstSeenAt = s.clock()
		}
		it.LastSyncedAt = s.clock()
		// 新条目的用户态必须是空的（不能凭空带已读）。
		it.ReadAt = nil
		it.DismissedAt = nil
		board[it.TaskKey] = it
		return true, false, nil
	}

	// 已存在：**保留用户态**，只更新 EOL 侧字段。
	it.FirstSeenAt = prev.FirstSeenAt
	it.ReadAt = prev.ReadAt
	it.DismissedAt = prev.DismissedAt
	it.LastSyncedAt = s.clock()

	changed := prev.Fingerprint != fp
	board[it.TaskKey] = it
	return false, changed, nil
}

// List 按截止时间升序返回；无截止的排最后。
func (s *MemoryStore) List(ctx context.Context, userID int64, includeDismissed bool) ([]Item, error) {
	if ctx == nil {
		return nil, errNilContext
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	board := s.items[userID]
	out := make([]Item, 0, len(board))
	for _, it := range board {
		if !includeDismissed && it.DismissedAt != nil {
			continue
		}
		out = append(out, it)
	}

	// 排序：有截止的按时间升序，无截止的排最后；同截止按 taskKey 稳定排序，
	// 否则 map 遍历顺序随机会让列表每次刷新都抖动。
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Deadline != nil && b.Deadline != nil:
			if !a.Deadline.Equal(*b.Deadline) {
				return a.Deadline.Before(*b.Deadline)
			}
		case a.Deadline != nil:
			return true
		case b.Deadline != nil:
			return false
		}
		return a.TaskKey < b.TaskKey
	})
	return out, nil
}

// Get 取单条。
func (s *MemoryStore) Get(ctx context.Context, userID int64, taskKey string) (Item, error) {
	if ctx == nil {
		return Item{}, errNilContext
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	board := s.items[userID]
	it, ok := board[taskKey]
	if !ok {
		return Item{}, ErrNotFound
	}
	return it, nil
}

// MarkRead 只写 ReadAt。
func (s *MemoryStore) MarkRead(ctx context.Context, userID int64, taskKeys []string, at time.Time) (int, error) {
	return s.forEachUser(taskKeys, func(it Item) (Item, bool) {
		if it.ReadAt != nil {
			return it, false // 已读，不重复计数
		}
		t := at
		it.ReadAt = &t
		return it, true
	}, userID)
}

// MarkDismissed 只写 DismissedAt（并顺带标记已读——忽略了就不该再算未读）。
func (s *MemoryStore) MarkDismissed(ctx context.Context, userID int64, taskKeys []string, at time.Time) (int, error) {
	return s.forEachUser(taskKeys, func(it Item) (Item, bool) {
		if it.DismissedAt != nil {
			return it, false
		}
		t := at
		it.DismissedAt = &t
		if it.ReadAt == nil {
			it.ReadAt = &t
		}
		return it, true
	}, userID)
}

// Restore 清空用户态，让条目重新出现在「新任务」里。
func (s *MemoryStore) Restore(ctx context.Context, userID int64, taskKeys []string) (int, error) {
	return s.forEachUser(taskKeys, func(it Item) (Item, bool) {
		if it.ReadAt == nil && it.DismissedAt == nil {
			return it, false
		}
		it.ReadAt = nil
		it.DismissedAt = nil
		return it, true
	}, userID)
}

// forEachUser 是三个用户态方法的公共骨架：只改命中的字段，
// 返回「实际发生变化」的条数（幂等调用返回 0 而不是任务数）。
func (s *MemoryStore) forEachUser(taskKeys []string, mutate func(Item) (Item, bool), userID int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	board := s.items[userID]
	affected := 0
	for _, k := range taskKeys {
		it, ok := board[k]
		if !ok {
			continue // 不存在的 key 静默跳过：客户端可能基于旧列表发请求
		}
		next, changed := mutate(it)
		if changed {
			board[k] = next
			affected++
		}
	}
	return affected, nil
}

// SyncState 读水位；无记录返回零值。
func (s *MemoryStore) SyncState(ctx context.Context, userID int64) (SyncState, error) {
	if ctx == nil {
		return SyncState{}, errNilContext
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if st, ok := s.states[userID]; ok {
		return st, nil
	}
	return SyncState{UserID: userID}, nil
}

// SaveSyncState 写水位。
func (s *MemoryStore) SaveSyncState(ctx context.Context, st SyncState) error {
	if ctx == nil {
		return errNilContext
	}
	if st.UserID == 0 {
		return errors.New("tasks: SaveSyncState 需要 userID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[st.UserID] = st
	return nil
}
