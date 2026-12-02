// Package about 是「关于农屿」业务域（客户端「关于」页的数据来源）。
//
// 它回答四件事：
//   - 农屿的版本历史（按大版本分组的发布记录，含每个小版本的更新说明）；
//   - 农屿获得的荣誉（小卡片列表）；
//   - 参与开发的人（IOT 工作室 + 广大同学，按职位分类）；
//   - 用户协议与隐私条款（分必需 / 可选，可选条款可开关）。
//
// 为什么单独成域而不是塞进 release：release 回答的是「客户端该装哪一版
// 安装包」（versionCode 单调、包体字节、强制更新门槛），而这里回答的是
// 「这个项目做过什么」——两者共享的只有「版本」这个词，字段、语义、
// 读者和写入方全不同。混在一起会让 release 的「最新 = versionCode 最大」
// 这条单调规则被一份纯展示用的历史表污染。
//
// 三条与 release 域刻意一致的取舍：
//  1. 本域**只读**；内容由管理端建表/种子维护，不由 App 写入；
//  2. 响应只下发客户端**需要**的字段，内部键与排序权重等不下发；
//  3. 空集合是正常态：没有荣誉就返回空数组，不返回 404。
//
// 本文件只放**纯类型与纯判定**（不碰 HTTP / SQL / 对象存储），
// 让契约能被纯 Go 单测直接覆盖——与 release/skin 的 contract.go 同一分层习惯。
package about

import (
	"strings"

	"nongyu-backend-plus/internal/apperr"
)

const (
	// BasePath 是本域 App 侧只读端点的前缀。
	BasePath = "/about"

	// HistoryPath 是版本历史端点。
	HistoryPath = BasePath + "/history"

	// HonorsPath 是荣誉列表端点。
	HonorsPath = BasePath + "/honors"

	// ContributorsPath 是开发人员名单端点。
	ContributorsPath = BasePath + "/contributors"

	// AgreementsPath 是协议条款端点。
	AgreementsPath = BasePath + "/agreements"

	// AdminBasePath 是管理端读写端点的前缀。
	AdminBasePath = "/admin/about"

	// ContributorGroupIOT 是「IOT 工作室」分组，客户端据此置顶。
	ContributorGroupIOT = "IOT工作室"

	// ContributorGroupStudent 是「广大同学」分组。
	ContributorGroupStudent = "广大同学"

	// AgreementKindRequired 是必需条款：客户端必须默认同意且不可关闭。
	AgreementKindRequired = "required"

	// AgreementKindOptional 是可选条款：客户端默认关闭、用户可开关。
	AgreementKindOptional = "optional"
)

// HistoryItem 是一个小版本（一次发布）的展示信息。
type HistoryItem struct {
	VersionCode int64    `json:"versionCode"`
	VersionName string   `json:"versionName"`
	Title       string   `json:"title"`
	Notes       []string `json:"notes"`
	ReleasedAt  string   `json:"releasedAt,omitempty"`
	// Current 标明这一条是否与当前最新发布的 versionCode 一致。
	//
	// 由服务端算好下发而不是让客户端比大小：客户端比大小需要知道
	// 「最新」的口径（本域 = versionCode 最大者），多一个真值来源就多一处漂移。
	Current bool `json:"current"`
}

// HistoryGroup 是按大版本分组的历史记录。
//
// 分组的依据是大版本的排序键 MajorTitle——它由管理端维护（形如「v0.5 系列」），
// 服务端不解析版本名里的数字：版本名是自由文本，解析必错（0.0.65test 这类
// 命名在仓库里真实存在）。
type HistoryGroup struct {
	MajorTitle string        `json:"majorTitle"`
	Summary    string        `json:"summary,omitempty"`
	ReleasedAt string        `json:"releasedAt,omitempty"`
	Items      []HistoryItem `json:"items"`
}

// Honor 是一条荣誉。
type Honor struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Issuer      string `json:"issuer"`
	Level       string `json:"level,omitempty"`
	Date        string `json:"date,omitempty"`
	Description string `json:"description,omitempty"`
	IconURL     string `json:"iconUrl,omitempty"`
	SortOrder   int    `json:"-"`
}

// Contributor 是一个开发人员。
type Contributor struct {
	ID           int64  `json:"id"`
	Group        string `json:"group"`
	AvatarURL    string `json:"avatarUrl,omitempty"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	Contribution string `json:"contribution,omitempty"`
	SortOrder    int    `json:"-"`
}

// Agreement 是一条协议条款。
type Agreement struct {
	// Key 是稳定标识（如 "privacy"），客户端据此记住用户的开关状态。
	// 用 key 而不是 id：条款改版会新插入一条，用户的选择不该因此丢失。
	Key     string `json:"key"`
	Title   string `json:"title"`
	Kind    string `json:"kind"`
	Content string `json:"content"`
	// Version 是条款版本，条款实质变化时必须递增，客户端据此让用户重新确认。
	Version string `json:"version"`
}

// ValidateGroup 判定分组是否属于两个已知值。
func ValidateGroup(g string) error {
	g = strings.TrimSpace(g)
	switch g {
	case ContributorGroupIOT, ContributorGroupStudent:
		return nil
	default:
		return apperr.Errorf(apperr.CodeValidationFailed,
			"group 只能是 %q 或 %q，得到 %q", ContributorGroupIOT, ContributorGroupStudent, g)
	}
}

// ValidateAgreementKind 判定条款类型。
func ValidateAgreementKind(k string) error {
	switch k {
	case AgreementKindRequired, AgreementKindOptional:
		return nil
	default:
		return apperr.Errorf(apperr.CodeValidationFailed,
			"kind 只能是 %q 或 %q，得到 %q", AgreementKindRequired, AgreementKindOptional, k)
	}
}

// ValidateAgreementKey 判定条款 key 可用作 URL 段与存储键。
//
// 只放行小写字母、数字与连字符：key 会出现在客户端本地存储键里，
// 也会被管理端用作幂等更新依据，宽松的字符集只会制造难查的歧义。
func ValidateAgreementKey(k string) error {
	if k == "" {
		return apperr.Errorf(apperr.CodeValidationFailed, "条款 key 不能为空")
	}
	for _, r := range k {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if !ok {
			return apperr.Errorf(apperr.CodeValidationFailed,
				"条款 key %q 只能包含小写字母、数字与连字符", k)
		}
	}
	return nil
}

// GroupOrder 返回分组在响应里的排序权重：IOT 工作室在前，广大同学在后。
//
// 放在服务端而不是客户端：排序是「谁是这个项目的核心」这一产品判断，
// 产品改主意时不应要求发版。
func GroupOrder(g string) int {
	if g == ContributorGroupIOT {
		return 0
	}
	return 1
}
