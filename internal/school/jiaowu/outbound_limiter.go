package jiaowu

// 出站限流：限制后端**主动打教务**的频率。
//
// ## 为什么需要它
//
// 本仓的缓存定位原本是「加速查询」：TTL 到期（教务稳定类仅 1 小时）后
// 下一次 GET 就是 cache_miss，而 cache_miss 会触发 IssueSession /
// establishWebVPNSession —— 那是**后端主动发起的 CAS 三跳换票**。
// 同一个学生每小时至少一次，学校侧看到的就是一个账号高频登录 CAS。
//
// 缓存只能挡住「重复」请求：学生查 10 门不同课、不同学期，缓存一次都挡不住。
// 真正的防线是**出站限流**——超阈值就不发请求，直接告诉调用方稍后再试。
//
// ## 两个维度都要限
//
//   - **单学号**：防单个账号滥用（脚本刷、客户端 bug 循环重试）。
//   - **全局**：防总量异常。即使每个学生都只查几次，几百人同时在用也会
//     让教务看到一个 IP 段的高频登录，这是单学号限流挡不住的。
//
// 两个维度任一超限就拒绝，取「更严格的那个」。
//
// ## 为什么是「拒绝」而不是「排队/延迟」
//
// 排队会让请求堆积，且延迟后还是会打出去，对降低学校侧观察到的频率没有帮助。
// 直接拒绝让调用方自己退避（客户端可以显示「数据准备中，请稍候」）。
//
// ## 失败开放还是关闭
//
// 本限流器是**纯进程内计数**，不存在「依赖挂了要不要放行」的问题。
// 但要注意：多副本部署时各进程独立计数，全局维度会被放大 N 倍。
// 单副本（当前部署形态）下是准确的；将来水平扩容时需要换成 Redis 计数。

import (
	"errors"
	"sync"
	"time"

	"nongyu-backend-plus/internal/platform"
)

// 默认限流参数。
//
// 取值思路（按真实使用量算，不是拍脑袋）：
//
// 教务私有类（占个人配额）只有 8 个 dataType：课表/成绩/考试/学业进度/
// 排名/培养方案/学籍，加上新增的 5 个成绩范围扩展（scoreValidCredit 等
// 是同一批数据的不同口径，学生一次只会看一两种）。
//
// 正常学生一小时内最多查其中 4~6 个，但会有重试用例：
// 网络失败、切页面重进、下拉刷新。留足余量按 **30 次/小时**——
// 仍远低于脚本刷的频率（脚本一秒就能打几十次），但不会误伤真人。
//
// 早期设成 10 次太紧：8 个私有类型全查一遍就只剩 2 次重试余量，
// 一次网络抖动就会把用户挡在门外。限流的目标是防脚本，不是卡真人。
const (
	DefaultPerUserLimit  = 30
	DefaultPerUserWindow = time.Hour
	DefaultGlobalLimit   = 120
	DefaultGlobalWindow  = time.Minute
)

// OutboundLimiter 限制后端主动打教务的频率。
//
// 两个维度独立计数；任一超限即拒绝。计数窗口是**滑动**的（按时间戳列表裁剪），
// 不是固定窗口——固定窗口在边界处会放行两倍流量。
type OutboundLimiter struct {
	mu    sync.Mutex
	clock platform.Clock

	perUserLimit  int
	perUserWindow time.Duration
	userHits      map[string][]time.Time

	globalLimit  int
	globalWindow time.Duration
	globalHits   []time.Time
}

// LimiterOptions 构造限流器。零值字段用默认值补齐。
type LimiterOptions struct {
	Clock platform.Clock
	// PerUserLimit / PerUserWindow：单学号维度。
	PerUserLimit  int
	PerUserWindow time.Duration
	// GlobalLimit / GlobalWindow：全局维度。
	GlobalLimit  int
	GlobalWindow time.Duration
}

// NewOutboundLimiter 构造限流器。
func NewOutboundLimiter(opts LimiterOptions) *OutboundLimiter {
	clock := opts.Clock
	if clock == nil {
		clock = platform.NewRealClock()
	}
	l := &OutboundLimiter{
		clock:         clock,
		perUserLimit:  opts.PerUserLimit,
		perUserWindow: opts.PerUserWindow,
		globalLimit:   opts.GlobalLimit,
		globalWindow:  opts.GlobalWindow,
		userHits:      make(map[string][]time.Time),
	}
	if l.perUserLimit <= 0 {
		l.perUserLimit = DefaultPerUserLimit
	}
	if l.perUserWindow <= 0 {
		l.perUserWindow = DefaultPerUserWindow
	}
	if l.globalLimit <= 0 {
		l.globalLimit = DefaultGlobalLimit
	}
	if l.globalWindow <= 0 {
		l.globalWindow = DefaultGlobalWindow
	}
	return l
}

// OutboundDecision 是一次放行判定的结果。
//
// 拒绝时要能说清**是哪个维度**超的限——否则排查时只能看到「被限流了」，
// 不知道是某个用户在刷还是全站总量过高，处置方式完全不同。
type OutboundDecision struct {
	Allowed bool
	// Reason 为空表示放行；否则是 outbound_user_limited / outbound_global_limited。
	Reason string
	// RetryAfter 是建议的重试等待时长（拒绝时有意义）。
	RetryAfter time.Duration
}

// 拒绝原因码（与 audit 的 result 字段同一口径）。
const (
	OutboundUserLimited   = "outbound_user_limited"
	OutboundGlobalLimited = "outbound_global_limited"
)

// ErrOutboundThrottled 表示本次出站被限流拦下。
//
// 单独一个哨兵而不是复用其它错误：客户端要能区分
// 「被限流，稍后重试即可」与「票失效/目标拒绝」——三者的用户提示完全不同。
var ErrOutboundThrottled = errors.New("jiaowu: 出站请求过于频繁，请稍后重试")

// Allow 判断这次出站是否放行，并在放行时记一次命中。
//
// key 用学号（不是学生 ID）：教务侧看到的是学号，限流口径要与之对齐。
// key 为空时只计全局维度——未认证场景下不该有出站，但兜底不留漏洞。
func (l *OutboundLimiter) Allow(key string) OutboundDecision {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clock.Now()

	// ① 单学号维度。
	if key != "" {
		cutoff := now.Add(-l.perUserWindow)
		hits := pruneBefore(l.userHits[key], cutoff)
		if len(hits) >= l.perUserLimit {
			l.userHits[key] = hits
			return OutboundDecision{
				Reason:     OutboundUserLimited,
				RetryAfter: windowRemain(hits, l.perUserWindow, now),
			}
		}
		l.userHits[key] = append(hits, now)
	}

	// ② 全局维度。
	gcutoff := now.Add(-l.globalWindow)
	l.globalHits = pruneBefore(l.globalHits, gcutoff)
	if len(l.globalHits) >= l.globalLimit {
		// 注意：单学号已经记了一次命中。这是有意的——如果这里回滚，
		// 全局被限期间同一用户可以无限重试而不消耗自己的配额。
		return OutboundDecision{
			Reason:     OutboundGlobalLimited,
			RetryAfter: windowRemain(l.globalHits, l.globalWindow, now),
		}
	}
	l.globalHits = append(l.globalHits, now)

	return OutboundDecision{Allowed: true}
}

// pruneBefore 返回所有晚于 cutoff 的时间戳（就地覆盖，避免每次分配新切片）。
//
// 用 hits[:0] 复用底层数组：限流器是高频调用的，每次分配会让 GC 压力明显上升。
func pruneBefore(hits []time.Time, cutoff time.Time) []time.Time {
	kept := hits[:0]
	for _, t := range hits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// windowRemain 估算「最早那次命中滑出窗口还要多久」。
//
// 返回 0 表示算不出来（列表为空），调用方应给一个保守的默认值。
func windowRemain(hits []time.Time, window time.Duration, now time.Time) time.Duration {
	if len(hits) == 0 {
		return 0
	}
	earliest := hits[0]
	for _, t := range hits[1:] {
		if t.Before(earliest) {
			earliest = t
		}
	}
	remain := earliest.Add(window).Sub(now)
	if remain < 0 {
		return 0
	}
	return remain
}

// Refund 退还一次已记录的命中。
//
// 用于「配额已经扣了，但实际没有对学校造成负载」的场景：
// 例如 IssueSession 因没保管 tgt 而失败——那次调用根本没打出去，
// 不该占用用户的额度。不退还会让用户白掉一次机会。
//
// 只退还**最后一次**命中：退早了（比如退掉窗口内更早的那次）会让
// 计数与真实出站次数脱节，反而不好解释。
func (l *OutboundLimiter) Refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if key != "" {
		if hits := l.userHits[key]; len(hits) > 0 {
			l.userHits[key] = hits[:len(hits)-1]
		}
	}
	if len(l.globalHits) > 0 {
		l.globalHits = l.globalHits[:len(l.globalHits)-1]
	}
}

// Stats 返回当前窗口内的计数，供运维核对（**不修改任何状态**）。
//
// 注意不能复用 pruneBefore：那个函数用 `hits[:0]` 就地压缩，会改写底层数组。
// 在 Stats 里用它会污染真实计数（map 里的切片长度没变，但内容被打乱）。
// 所以这里只读计数，不裁剪。
func (l *OutboundLimiter) Stats() (userCount, globalCount int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()

	userCutoff := now.Add(-l.perUserWindow)
	for _, hits := range l.userHits {
		for _, t := range hits {
			if t.After(userCutoff) {
				userCount++
			}
		}
	}

	globalCutoff := now.Add(-l.globalWindow)
	for _, t := range l.globalHits {
		if t.After(globalCutoff) {
			globalCount++
		}
	}
	return userCount, globalCount
}
