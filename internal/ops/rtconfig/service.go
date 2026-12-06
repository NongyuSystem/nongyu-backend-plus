// Package rtconfig 是「运行时可变配置」。
//
// ## 与 env 配置的分工（改前必读）
//
// 本仓配置的绝大多数来自环境变量（config.Load），进程启动读一次、分发到各子域。
// 那类配置**在线改不生效**，只能改 .env 再重启容器——这是刻意的：
// 密钥、连接串、出站白名单改错一次就是安全事故，不该给一个「点一下立即生效」的按钮。
//
// 本包只装**允许热改、且改错了不会造成安全事故**的少数几项：
//
//	rate_limit_per_minute  限流阈值（改错只是误伤/放松流量）
//	weather_refresh_min    天气刷新间隔（改错只是多/少拉几次上游）
//	weather_cache_ttl_min  天气缓存时长
//	semester_end_dates     学期末切换日（影响稳定类缓存失效时机）
//
// 判断一项能不能进这里的标准：**改错的后果是「效果不对」而不是「数据泄露/越权」**。
// 任何涉及密钥、凭据、白名单、认证开关的配置，一律不得加入。
package rtconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// 可热改配置项的键名（也是 runtime_config 表的主键）。
const (
	KeyRateLimitPerMinute = "rate_limit_per_minute"
	KeyWeatherRefreshMin  = "weather_refresh_min"
	KeyWeatherCacheTTLMin = "weather_cache_ttl_min"
	KeySemesterEndDates   = "semester_end_dates"
)

// Def 描述一个可热改配置项。
type Def struct {
	Key string
	// Note 会写进库并展示给运维，说明这一项影响什么。
	Note string
	// Validate 校验值；返回错误则拒绝写入。
	Validate func(raw json.RawMessage) error
}

// Defs 是可热改配置项的**白名单**。
//
// 不在这个 map 里的 key，写入一律被拒——否则运维能手写任意 key 进库，
// 而读取方看到未知 key 只能忽略，等于静默无效。
var Defs = map[string]Def{
	KeyRateLimitPerMinute: {
		Key:  KeyRateLimitPerMinute,
		Note: "每用户每分钟请求上限。立即生效（限流器读实时值），只影响新请求。",
		Validate: func(raw json.RawMessage) error {
			_, err := decodePositiveInt(raw)
			return err
		},
	},
	KeyWeatherRefreshMin: {
		Key:  KeyWeatherRefreshMin,
		Note: "天气定时刷新间隔（分钟）。下次调度生效。",
		Validate: func(raw json.RawMessage) error {
			_, err := decodePositiveInt(raw)
			return err
		},
	},
	KeyWeatherCacheTTLMin: {
		Key:  KeyWeatherCacheTTLMin,
		Note: "天气缓存存活时间（分钟）。立即生效。",
		Validate: func(raw json.RawMessage) error {
			_, err := decodePositiveInt(raw)
			return err
		},
	},
	KeySemesterEndDates: {
		Key:  KeySemesterEndDates,
		Note: "学期末切换日（MM-DD，逗号分隔，如 07-10,01-10）。影响稳定类缓存失效时机，立即生效。",
		Validate: func(raw json.RawMessage) error {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return fmt.Errorf("值必须是字符串")
			}
			if strings.TrimSpace(s) == "" {
				return fmt.Errorf("不能为空；要恢复默认请删除该项")
			}
			for _, part := range strings.Split(s, ",") {
				if !validMonthDay(strings.TrimSpace(part)) {
					return fmt.Errorf("%q 不是合法的 MM-DD", strings.TrimSpace(part))
				}
			}
			return nil
		},
	},
}

func decodePositiveInt(raw json.RawMessage) (int, error) {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("值必须是整数")
	}
	if n <= 0 {
		return 0, fmt.Errorf("必须大于 0")
	}
	return n, nil
}

// validMonthDay 判定 "MM-DD" 形式。
func validMonthDay(s string) bool {
	if len(s) != 5 || s[2] != '-' {
		return false
	}
	mo, d := s[0:2], s[3:5]
	for _, r := range mo + d {
		if r < '0' || r > '9' {
			return false
		}
	}
	m := (int(mo[0]-'0') * 10) + int(mo[1]-'0')
	day := (int(d[0]-'0') * 10) + int(d[1]-'0')
	return m >= 1 && m <= 12 && day >= 1 && day <= 31
}

// Item 是一项配置的当前值。
type Item struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	Note  string          `json:"note,omitempty"`
	// UpdatedBy / UpdatedAt 只在「库里真有这条」时有值；
	// 没有这条时回的是环境变量/代码默认值，两者要能让运维分清。
	UpdatedBy string `json:"updatedBy,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// FromEnv 为真表示当前值来自环境变量（库里没覆盖）。
	FromEnv bool `json:"fromEnv"`
}

// Repo 是运行时配置的持久化接缝。
type Repo interface {
	// All 返回库里已覆盖的项。
	All(ctx context.Context) (map[string]Item, error)
	// Put 写入/覆盖一项。
	Put(ctx context.Context, key string, value json.RawMessage, note, by string) error
	// Delete 删除一项（恢复默认）；不存在时幂等。
	Delete(ctx context.Context, key string) error
}

// Service 读配置，带进程内缓存。
//
// 为什么缓存：限流器在**每个请求**上都会读这个值，不能每次都打库。
// 写操作会主动失效缓存，所以读到的一定是「本进程内最近一次写入之后」的值。
type Service struct {
	repo Repo
	// envDefaults 是环境变量给出的默认值（库里没覆盖时用）。
	envDefaults map[string]json.RawMessage

	mu    sync.RWMutex
	cache map[string]json.RawMessage
	// hooks 是「某项变化时通知谁」。
	hooks map[string][]func(json.RawMessage)
}

// New 构造服务。envDefaults 可为 nil。
func New(repo Repo, envDefaults map[string]json.RawMessage) *Service {
	return &Service{
		repo:        repo,
		envDefaults: envDefaults,
		cache:       map[string]json.RawMessage{},
		hooks:       map[string][]func(json.RawMessage){},
	}
}

// OnChange 注册某项变更回调（装配层用它把值推给限流器等）。
func (s *Service) OnChange(key string, fn func(json.RawMessage)) {
	s.hooks[key] = append(s.hooks[key], fn)
}

// Load 从库加载全部覆盖项进缓存，并触发一次回调（启动时用）。
func (s *Service) Load(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	items, err := s.repo.All(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	for k, it := range items {
		s.cache[k] = it.Value
	}
	s.mu.Unlock()
	for k := range items {
		s.fireChange(k)
	}
	return nil
}

// Int 读一个整数配置；库里没有时回落到 envDefaults，再没有就用 fallback。
func (s *Service) Int(ctx context.Context, key string, fallback int) int {
	raw := s.rawOf(ctx, key)
	if raw == nil {
		return fallback
	}
	if n, err := decodePositiveInt(raw); err == nil {
		return n
	}
	return fallback
}

// String 读一个字符串配置。
func (s *Service) String(ctx context.Context, key, fallback string) string {
	raw := s.rawOf(ctx, key)
	if raw == nil {
		return fallback
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil || v == "" {
		return fallback
	}
	return v
}

// rawOf 返回某项的当前原始值：优先缓存（含库覆盖），其次 envDefaults。
func (s *Service) rawOf(ctx context.Context, key string) json.RawMessage {
	s.mu.RLock()
	if v, ok := s.cache[key]; ok {
		s.mu.RUnlock()
		return v
	}
	s.mu.RUnlock()

	// 缓存未命中：库里可能没有覆盖，可能是别的实例改的。
	if s.repo != nil {
		items, err := s.repo.All(ctx)
		if err == nil {
			s.mu.Lock()
			for k, it := range items {
				s.cache[k] = it.Value
			}
			s.mu.Unlock()
			s.mu.RLock()
			v, ok := s.cache[key]
			s.mu.RUnlock()
			if ok {
				return v
			}
		}
	}
	if v, ok := s.envDefaults[key]; ok {
		return v
	}
	return nil
}

// Items 返回全部可热改项的当前值（管理端展示用）。
func (s *Service) Items(ctx context.Context) ([]Item, error) {
	var stored map[string]Item
	if s.repo != nil {
		v, err := s.repo.All(ctx)
		if err != nil {
			return nil, err
		}
		stored = v
	}

	out := make([]Item, 0, len(Defs))
	for key, def := range Defs {
		item := Item{Key: key, Note: def.Note}
		if it, ok := stored[key]; ok {
			item.Value = it.Value
			item.UpdatedBy = it.UpdatedBy
			item.UpdatedAt = it.UpdatedAt
		} else if v, ok := s.envDefaults[key]; ok {
			item.Value = v
			item.FromEnv = true
		}
		out = append(out, item)
	}
	// 稳定顺序：map 遍历是随机的，管理台列表不能每次刷新都换位置。
	slices.SortFunc(out, func(a, b Item) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// Set 写入一项配置。
func (s *Service) Set(ctx context.Context, key string, value json.RawMessage, by string) error {
	def, ok := Defs[key]
	if !ok {
		return fmt.Errorf("rtconfig: %q 不是可在线修改的配置项（可在本包的 Defs 里查看白名单）", key)
	}
	if err := def.Validate(value); err != nil {
		return fmt.Errorf("rtconfig: %q 的值不合法：%w", key, err)
	}
	if s.repo == nil {
		// 没有库时只改进程内缓存：单实例场景可用，重启即失效——
		// 明确记录在日志里由调用方决定是否接受。
		s.mu.Lock()
		s.cache[key] = value
		s.mu.Unlock()
		s.fireChange(key)
		return nil
	}
	if err := s.repo.Put(ctx, key, value, def.Note, by); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache[key] = value
	s.mu.Unlock()
	s.fireChange(key)
	return nil
}

// Reset 删除一项覆盖，恢复为环境变量/代码默认值。
func (s *Service) Reset(ctx context.Context, key string) error {
	if _, ok := Defs[key]; !ok {
		return fmt.Errorf("rtconfig: %q 不是可在线修改的配置项", key)
	}
	if s.repo != nil {
		if err := s.repo.Delete(ctx, key); err != nil {
			return err
		}
	}
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
	s.fireChange(key)
	return nil
}

func (s *Service) fireChange(key string) {
	for _, fn := range s.hooks[key] {
		fn(s.rawOf(context.Background(), key))
	}
}
