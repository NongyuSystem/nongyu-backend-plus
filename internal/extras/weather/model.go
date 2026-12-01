// Package weather 提供"按校区查当前天气"的小功能。
//
// 判定为 extras 而非完整业务域：它就是「定时拉三份天气 → 缓存 → 客户端按
// 校区读缓存」这一条直线，没有复杂领域模型、没有工作流、没有扩展需求。
//
// 数据源是中国天气网的实况接口（免 key，国内可达）：
//
//	GET https://d1.weather.com.cn/sk_2d/<城市ID>.html
//
// **必须带 Referer: http://www.weather.com.cn/**，否则 403（2026-12-01 实测）。
// 响应形如 `var dataSK={...};`，解析时剥掉前后缀。这是非官方接口，字段可能
// 变动，解析器对缺字段做零值容错，绝不 panic。
package weather

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"nongyu-backend-plus/internal/apperr"
	"nongyu-backend-plus/internal/extras/classroom"
)

// Campus 复用教室域的校区枚举，客户端传的 campus 与 /classrooms 一致，
// 不再引入第二套 id（避免「天气的 yaan 和教室的 yaan 不是一回事」）。
type Campus = classroom.Campus

// 缓存键前缀。RedisCache 会再加自己的 cache: 前缀，最终形如 nongyu:cache:weather:yaan。
const cacheKeyPrefix = "weather:"

// cacheKey 返回某校区的缓存键。
func cacheKey(c Campus) string { return cacheKeyPrefix + string(c) }

// CityCatalog 是校区 → 中国天气网城市 ID 的映射。
//
// ID 是 2026-12-01 实测确认的（直接拉 sk_2d 接口读 cityname 字段）：
//
//	yaan        → 101271701（城市名「雅安」）
//	chengdu     → 101270104（城市名「温江」；川农成都校区在温江，比成都市区 101270101 更准）
//	dujiangyan  → 101270111（城市名「都江堰」）
//
// 注意：常见公开资料里的「雅安 101271601」其实是凉山，别用。
type CityCatalog struct {
	Yaan       string
	Chengdu    string
	Dujiangyan string
}

// DefaultCityCatalog 返回实测确认的默认城市 ID。
func DefaultCityCatalog() CityCatalog {
	return CityCatalog{
		Yaan:       "101271701",
		Chengdu:    "101270104",
		Dujiangyan: "101270111",
	}
}

// City 返回校区对应的城市 ID。
func (c CityCatalog) City(campus Campus) (string, bool) {
	switch campus {
	case classroom.CampusYaan:
		return c.Yaan, true
	case classroom.CampusChengdu:
		return c.Chengdu, true
	case classroom.CampusDujiangyan:
		return c.Dujiangyan, true
	default:
		return "", false
	}
}

// Weather 是返回给客户端的"当前校区天气"。
//
// 字段取自中国天气网实况；ObservedAt 是上游给的观测时刻（形如 "09:50"），
// FetchedAt 是后端拉取时刻，便于客户端判断数据新鲜度。
type Weather struct {
	Campus      Campus    `json:"campus"`
	CampusLabel string    `json:"campusLabel"`
	City        string    `json:"city"`
	Temperature string    `json:"temperature"` // 摄氏度，字符串原样（如 "11.2"）
	Weather     string    `json:"weather"`     // 天气现象（如 "多云"）
	WeatherCode string    `json:"weatherCode"` // 上游代码（如 "d01"）
	WindDir     string    `json:"windDir"`     // 风向（如 "东北风"）
	WindSpeed   string    `json:"windSpeed"`   // 风力（如 "1级"）
	Humidity    string    `json:"humidity"`    // 相对湿度（如 "100%"）
	AQI         string    `json:"aqi"`
	ObservedAt  string    `json:"observedAt"` // 上游观测时刻 "09:50"
	Date        string    `json:"date"`       // 上游日期 "12月01日(星期二)"
	FetchedAt   time.Time `json:"fetchedAt"`
}

// skResponse 对应 dataSK 的 JSON 结构；只声明需要的字段，其余忽略。
type skResponse struct {
	CityName    string `json:"cityname"`
	Temp        string `json:"temp"`
	Weather     string `json:"weather"`
	WeatherCode string `json:"weathercode"`
	WD          string `json:"WD"`
	WS          string `json:"WS"`
	SD          string `json:"sd"`
	AQI         string `json:"aqi"`
	Time        string `json:"time"`
	Date        string `json:"date"`
}

// parseDataSK 解析 `var dataSK={...};` 形态的响应。
//
// 容错：去掉空白、剥掉 `var dataSK=` 前缀与结尾分号、找不到 JSON 起点就报错。
func parseDataSK(body string) (skResponse, error) {
	var out skResponse
	s := strings.TrimSpace(body)
	if i := strings.Index(s, "{"); i >= 0 {
		s = s[i:]
	}
	if j := strings.LastIndex(s, "}"); j >= 0 {
		s = s[:j+1]
	}
	if !strings.HasPrefix(s, "{") {
		return out, fmt.Errorf("weather: 响应不是 dataSK JSON：%.40s", body)
	}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return out, fmt.Errorf("weather: 解析 dataSK 失败：%w", err)
	}
	return out, nil
}

// toWeather 把上游响应映射为对外的 Weather。city 缺失时用 cityID 兜底。
func toWeather(campus Campus, cityID string, fetchedAt time.Time, sk skResponse) Weather {
	city := sk.CityName
	if city == "" {
		city = cityID
	}
	return Weather{
		Campus:      campus,
		CampusLabel: campus.Label(),
		City:        city,
		Temperature: sk.Temp,
		Weather:     sk.Weather,
		WeatherCode: sk.WeatherCode,
		WindDir:     sk.WD,
		WindSpeed:   sk.WS,
		Humidity:    sk.SD,
		AQI:         sk.AQI,
		ObservedAt:  sk.Time,
		Date:        sk.Date,
		FetchedAt:   fetchedAt,
	}
}

// notFound 返回 campus 非法的统一错误。
func notFound() error {
	return apperr.Errorf(apperr.CodeNotFound, "暂不支持该校区，可用：yaan / chengdu / dujiangyan")
}
