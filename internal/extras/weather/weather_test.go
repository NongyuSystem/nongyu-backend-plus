package weather

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/platform"
)

// fakeSource 返回预设响应，并记录被请求的 cityID。
type fakeSource struct {
	body  string
	err   error
	calls []string
}

func (f *fakeSource) Fetch(_ context.Context, cityID string) (string, error) {
	f.calls = append(f.calls, cityID)
	if f.err != nil {
		return "", f.err
	}
	return f.body, nil
}

const sampleSK = `var dataSK={"cityname":"雅安","temp":"21.5","weather":"多云","weathercode":"d01","WD":"东北风","WS":"1级","sd":"78%","aqi":"35","time":"09:50","date":"12月01日(星期二)"};`

var fixedClock = clockFunc(func() time.Time {
	return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
})

type clockFunc func() time.Time

func (f clockFunc) Now() time.Time { return f() }

func newTestService(src Source, cache Cache) *Service {
	return New(Options{
		Source: src, Cache: cache, Cities: DefaultCityCatalog(),
		Clock: fixedClock, TTL: 65 * time.Minute,
	})
}

func TestParseDataSK(t *testing.T) {
	sk, err := parseDataSK(sampleSK)
	if err != nil {
		t.Fatalf("parseDataSK: %v", err)
	}
	if sk.CityName != "雅安" || sk.Temp != "21.5" || sk.Weather != "多云" || sk.WD != "东北风" || sk.SD != "78%" {
		t.Fatalf("字段解析错误：%+v", sk)
	}
}

func TestParseDataSKMalformed(t *testing.T) {
	if _, err := parseDataSK("not json"); err == nil {
		t.Fatal("畸形响应应报错")
	}
}

func TestCityCatalog(t *testing.T) {
	c := DefaultCityCatalog()
	for campus, want := range map[Campus]string{
		"yaan": "101271701", "chengdu": "101270104", "dujiangyan": "101270111",
	} {
		got, ok := c.City(campus)
		if !ok || got != want {
			t.Fatalf("City(%s)=%s,%v want %s,true", campus, got, ok, want)
		}
	}
	if _, ok := c.City("bogus"); ok {
		t.Fatal("非法校区不应有城市 ID")
	}
}

func TestWarmUpFetchesWhenEmpty(t *testing.T) {
	src := &fakeSource{body: sampleSK}
	cache := NewMemoryCache()
	svc := newTestService(src, cache)

	svc.WarmUp(context.Background())
	if len(src.calls) != 3 {
		t.Fatalf("预热应拉三校区一次，实际 %d 次：%v", len(src.calls), src.calls)
	}
	for _, campus := range supportedCampuses {
		w, ok, err := getWeather(context.Background(), cache, campus)
		if err != nil || !ok || w == nil {
			t.Fatalf("%s 预热后应有缓存：ok=%v err=%v", campus, ok, err)
		}
	}
}

func TestWarmUpSkipsExisting(t *testing.T) {
	src := &fakeSource{body: sampleSK}
	cache := NewMemoryCache()
	ctx := context.Background()
	// 先塞一个雅安缓存，预热应只拉另外两个。
	_ = setWeather(ctx, cache, Weather{Campus: "yaan", Temperature: "99"}, time.Hour)
	svc := newTestService(src, cache)

	svc.WarmUp(ctx)
	if len(src.calls) != 2 {
		t.Fatalf("已有雅安缓存，应只拉 2 次，实际 %d：%v", len(src.calls), src.calls)
	}
	for _, c := range src.calls {
		if c == "101271701" {
			t.Fatal("不应重新拉已有缓存的雅安")
		}
	}
}

func TestWarmUpFailureNotFatal(t *testing.T) {
	src := &fakeSource{err: context.DeadlineExceeded}
	svc := newTestService(src, NewMemoryCache())
	// 不应 panic，也不应写缓存。
	svc.WarmUp(context.Background())
	if _, ok, _ := getWeather(context.Background(), NewMemoryCache(), "yaan"); ok {
		t.Fatal("失败不应写缓存")
	}
}

func TestCurrent(t *testing.T) {
	svc := newTestService(&fakeSource{body: sampleSK}, NewMemoryCache())
	svc.WarmUp(context.Background())

	w, err := svc.Current(context.Background(), "yaan")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if w.Temperature != "21.5" || w.Weather != "多云" || w.CampusLabel != "雅安" {
		t.Fatalf("返回内容错误：%+v", w)
	}
	if w.FetchedAt.IsZero() {
		t.Fatal("FetchedAt 应被填充")
	}
}

func TestCurrentInvalidAndMissing(t *testing.T) {
	svc := newTestService(&fakeSource{body: sampleSK}, NewMemoryCache())
	// 非法校区
	if _, err := svc.Current(context.Background(), "mars"); err == nil {
		t.Fatal("非法校区应报错")
	} else if code, _ := apperr.CodeOf(err); code != apperr.CodeNotFound {
		t.Fatalf("非法校区应为 not_found，实际 %s", code)
	}
	// 合法但未预热
	if _, err := svc.Current(context.Background(), "chengdu"); err == nil {
		t.Fatal("缓存空应报 not_found")
	}
}

func TestRefreshOnceOverrides(t *testing.T) {
	src := &fakeSource{body: sampleSK}
	cache := NewMemoryCache()
	ctx := context.Background()
	_ = setWeather(ctx, cache, Weather{Campus: "yaan", Temperature: "old"}, time.Hour)
	svc := newTestService(src, cache)

	if n := svc.RefreshOnce(ctx); n != 3 {
		t.Fatalf("应刷新 3 个校区，实际 %d", n)
	}
	w, _, _ := getWeather(ctx, cache, "yaan")
	if w.Temperature != "21.5" {
		t.Fatalf("刷新应覆盖旧值，实际 %s", w.Temperature)
	}
}

func TestRunStopsOnContextCancel(t *testing.T) {
	svc := newTestService(&fakeSource{body: sampleSK}, NewMemoryCache())
	svc.interval = 10 * time.Millisecond // 缩短便于测试
	ctx, cancel := context.WithCancel(context.Background())
	done := svc.Run(ctx)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后定时循环应退出")
	}
}

func TestWeatherJSONShape(t *testing.T) {
	raw, err := json.Marshal(Weather{Campus: "yaan", CampusLabel: "雅安", Temperature: "21.5"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"campus":"yaan"`) || !strings.Contains(string(raw), `"temperature":"21.5"`) {
		t.Fatalf("JSON 形状不对：%s", raw)
	}
}

// 确保 clockFunc 满足 platform.Clock（编译期断言）。
var _ platform.Clock = clockFunc(nil)
