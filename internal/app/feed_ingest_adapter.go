package app

// 把二课域的回灌票据能力适配给 feed 域。
//
// ## 为什么要适配层
//
// feed 是通用内容域，它不该 import school/secondclass（否则「内容流」
// 就绑死在某个学校的二课实现上）。feed 侧只声明一个窄接口：
//
//	ConsumeIngestTicket(token, userID string) (dataType string, err error)
//
// 这里负责把 secondclass 的错误翻译成 feed 的哨兵错误——
// 两个域各自定义错误，映射只在这一处，别处不重复翻译。

import (
	"context"
	"errors"
	"fmt"

	"nongyu-backend-plus/internal/content/feed"
	"nongyu-backend-plus/internal/school/secondclass"
)

// feedIngestVerifier 把 secondclass.Service 适配成 feed.IngestTicketVerifier。
type feedIngestVerifier struct {
	svc *secondclass.Service
}

// ConsumeIngestTicket 校验并一次性消费票据。
func (v feedIngestVerifier) ConsumeIngestTicket(token, userID string) (string, error) {
	_, dt, err := v.svc.ConsumeIngestTicket(token, userID)
	if err != nil {
		return "", translateIngestErr(err)
	}
	return dt, nil
}

// translateIngestErr 把二课侧票据错误翻成 feed 侧哨兵错误。
//
// 为什么要在边界翻译而不是让 feed 直接判断二课的错误：
// 那样 feed 就得 import secondclass，两个域耦合。
// 翻译层只此一处，新增错误在这里补一行即可。
func translateIngestErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, secondclass.ErrIngestTicketMissing):
		return feed.ErrTicketMissing
	case errors.Is(err, secondclass.ErrIngestTicketExpired):
		return feed.ErrTicketExpired
	case errors.Is(err, secondclass.ErrIngestTicketUsed):
		return feed.ErrTicketUsed
	case errors.Is(err, secondclass.ErrIngestTicketUser):
		return feed.ErrTicketWrongUser
	case errors.Is(err, secondclass.ErrIngestTicketScope):
		return feed.ErrTicketWrongScope
	default:
		return feed.ErrTicketInvalid
	}
}

// feedRecipeProvider 把 secondclass 的配方能力适配成 feed.RecipeProvider。
//
// ## 为什么不让 feed 自己拼配方
//
// 配方是「二课平台的上游契约」（路径、参数、设备头、凭据位置）。
// 那份知识属于 secondclass 域；feed 只负责「什么时候要刷新」，
// 不负责「怎么抓」。
//
// ## 为什么不复用 cache_miss 的 handler
//
// cache_miss 是 HTTP 端点，内部有 gin.Context 依赖。
// 这里直接调 Service 层，避免 feed 依赖 HTTP 细节。
type feedRecipeProvider struct {
	svc *secondclass.Service
}

var _ feed.RecipeProvider = (*feedRecipeProvider)(nil)

// RecipeFor 返回 actList 的配方与回灌票据。
//
// 票据一次性、15 分钟有效（由 secondclass 侧决定），
// feed 只透传给客户端。
func (p *feedRecipeProvider) RecipeFor(ctx context.Context, dataType, userID string) (any, string, int, error) {
	dt, ok := secondclass.ParseDataType(dataType)
	if !ok {
		return nil, "", 0, fmt.Errorf("feed: 未知的 dataType %q", dataType)
	}

	// 配方：与 cache_miss 下发的同一份。
	// BuildRecipe 是纯函数，不触网、不依赖缓存状态。
	recipe, ok := secondclass.RecipeFor(dt)
	if !ok {
		return nil, "", 0, fmt.Errorf("feed: dataType %q 没有配方", dataType)
	}

	// 票据：只给允许回灌的类型签。
	token, ttl, err := p.svc.IssueIngestTicket(userID, dt)
	if err != nil {
		// 签票失败不影响下发配方：客户端仍能取数，只是不能回灌。
		// 但那样刷新就没意义了，所以这里如实返回错误，由 feed 决定不下发。
		return nil, "", 0, err
	}
	return recipe, token, ttl, nil
}
