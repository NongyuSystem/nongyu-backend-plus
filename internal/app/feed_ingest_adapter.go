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
	"errors"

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
