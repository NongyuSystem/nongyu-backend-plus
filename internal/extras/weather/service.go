package weather

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"nongyu-backend-plus/internal/extras/classroom"
	"nongyu-backend-plus/internal/platform"
)

// supportedCampuses 是本项目支持的三校区，预热/刷新都按这个列表跑。
var supportedCampuses = []Campus{
	classroom.CampusYaan,
	classroom.CampusChengdu,
	classroom.CampusDujiangyan,
}

// Options 是 Service 的依赖。
type Options struct {
	Source Source
	Cache  Cache
	Cities CityCatalog
	Clock  platform.Clock
	// TTL 是写缓存的存活时间。
	TTL time.Duration
	// RefreshInterval 是定时刷新周期；<=0 时用默认值。
	RefreshInterval time.Duration
	Logger          *slog.Logger
}

const (
	defaultTTL      = 65 * time.Minute
	defaultInterval = 60 * time.Minute
)

// Service 是天气小功能的业务逻辑。
type Service struct {
	source   Source
	cache    Cache
	cities   CityCatalog
	clock    platform.Clock
	ttl      time.Duration
	interval time.Duration
	logger   *slog.Logger

	stopOnce sync.Once
	stopCh   chan struct{}
}

// New 构造 Service。
func New(opts Options) *Service {
	if opts.Source == nil {
		panic("weather: Options.Source 必填")
	}
	if opts.Cache == nil {
		// 无 Redis 也无外部缓存时给内存兜底，保证端点可用。
		opts.Cache = NewMemoryCache()
	}
	if opts.Clock == nil {
		opts.Clock = platform.NewRealClock()
	}
	if opts.TTL <= 0 {
		opts.TTL = defaultTTL
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = defaultInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Service{
		source: opts.Source, cache: opts.Cache, cities: opts.Cities,
		clock: opts.Clock, ttl: opts.TTL, interval: opts.RefreshInterval,
		logger: opts.Logger, stopCh: make(chan struct{}),
	}
}

// WarmUp 启动时预热：对每个校区，缓存 key 为空则拉一次并写入。
//
// 失败只记日志、不返回错误——预热失败不该让进程起不来（跟其它可选依赖一致），
// 下一轮 RefreshOnce 会重试。
func (s *Service) WarmUp(ctx context.Context) {
	for _, campus := range supportedCampuses {
		if w, ok, err := getWeather(ctx, s.cache, campus); err != nil {
			s.logger.Warn("天气预热：读缓存失败", "campus", campus, "err", err)
			continue
		} else if ok && w != nil {
			continue // 已有数据，不重复请求
		}
		if err := s.refreshOne(ctx, campus); err != nil {
			s.logger.Warn("天气预热：拉取失败，等下轮重试", "campus", campus, "err", err)
		}
	}
}

// RefreshOnce 拉一轮：刷新全部校区。单校区失败不影响其它校区。
func (s *Service) RefreshOnce(ctx context.Context) int {
	ok := 0
	for _, campus := range supportedCampuses {
		if err := s.refreshOne(ctx, campus); err != nil {
			s.logger.Warn("天气刷新失败", "campus", campus, "err", err)
			continue
		}
		ok++
	}
	return ok
}

// refreshOne 拉一个校区并写缓存。
func (s *Service) refreshOne(ctx context.Context, campus Campus) error {
	cityID, ok := s.cities.City(campus)
	if !ok || cityID == "" {
		return notFound()
	}
	body, err := s.source.Fetch(ctx, cityID)
	if err != nil {
		return err
	}
	sk, err := parseDataSK(body)
	if err != nil {
		return err
	}
	w := toWeather(campus, cityID, s.clock.Now(), sk)
	return setWeather(ctx, s.cache, w, s.ttl)
}

// Current 读某校区的当前天气（只读缓存，不现场打源）。
//
// 缓存空或未命中返回 not_found——避免每次缓存缺失都穿透到上游；
// 数据由预热和定时刷新填充。
func (s *Service) Current(ctx context.Context, campusRaw string) (*Weather, error) {
	campus, ok := classroom.ParseCampus(campusRaw)
	if !ok {
		return nil, notFound()
	}
	w, hit, err := getWeather(ctx, s.cache, campus)
	if err != nil {
		return nil, err
	}
	if !hit || w == nil {
		return nil, notFound()
	}
	return w, nil
}

// Run 启动后台循环：先在 goroutine 内预热一次（key 空则拉），再按周期刷新。
//
// **预热放在 goroutine 内而非装配阶段同步执行**：装配应该是纯构造、零网络副作用，
// 否则所有用 MockHTTPDoer 断言「装配零出站」的测试都会被这几个请求污染，
// 且同步拉取会拖慢进程启动。返回在 ctx 取消或 Stop() 后关闭的 done channel。
// 单轮失败只记日志，等下个 tick 再试（与 jiaowu.RenewScheduler 同风格）。
func (s *Service) Run(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.WarmUp(ctx) // 启动时 key 空则拉一次；失败只记日志
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.RefreshOnce(ctx)
			}
		}
	}()
	return done
}

// Stop 幂等停止定时循环。
func (s *Service) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}
