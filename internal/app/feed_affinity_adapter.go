package app

// 内容流画像的装配适配器。
//
// ## 为什么直接查库而不是接身份域
//
// 身份域没有暴露「取用户学院/专业」的接口（只有登录流程内部用）。
// 为一个只读的两列查询去改身份域的公开接口，会影响它的封装边界；
// 而这里只需要 `select college, major from user_profiles where user_id=$1`。
//
// 若将来身份域提供了正式读接口，把本文件换成调用它即可——接口形状不变。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/feed"
)

// authorNamesOf 构造作者名解析器；无 PG 时返回 nil（适配器会自动跳过）。
func authorNamesOf(pool *pgxpool.Pool) AuthorNameProvider {
	if pool == nil {
		return nil
	}
	return &pgAuthorNameProvider{pool: pool}
}

// pgProfileProvider 从 user_profiles 读学院与专业。
type pgProfileProvider struct {
	pool *pgxpool.Pool
}

// pgAuthorNameProvider 从 user_profiles 读**昵称**。
//
// ## 为什么必须用 nickname 而不是 name
//
// `name` 是来自统一身份认证的**真实姓名**。`/feed` 是所有人可见的公共流，
// 把真名放进去等于向全校公开用户身份——这是隐私红线。
//
// 因此：
//   - 优先 nickname（用户自设的展示名）；
//   - nickname 为空时用「用户<id>」这种不可反查的标识；
//   - **永不回退到 name**。
//
// 这条规则在 profileDisplayName 里统一实现，别处不要另写一份。
type pgAuthorNameProvider struct {
	pool *pgxpool.Pool
}

// 编译期断言。
var _ AuthorNameProvider = (*pgAuthorNameProvider)(nil)

// NameOf 返回用户**昵称**；nickname 为空时返回「用户<id>」。
//
// 返回值保证非空且不含真实姓名。查不到用户时同样返回占位名——
// 调用方拿到空串会导致 payload.authorName 缺失，
// 不如给个稳定占位符让客户端展示一致。
func (p *pgAuthorNameProvider) NameOf(ctx context.Context, userID int64) (string, error) {
	const q = `SELECT nickname FROM user_profiles WHERE user_id = $1`
	var nickname string
	err := p.pool.QueryRow(ctx, q, userID).Scan(&nickname)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 用户还没有 profile 记录：给占位名，不报错。
			return placeholderName(userID), nil
		}
		return "", fmt.Errorf("feed: 读作者昵称失败：%w", err)
	}
	return profileDisplayName(nickname, userID), nil
}

// profileDisplayName 是「对外展示名」的唯一实现。
//
// 规则：有 nickname 用 nickname，否则用「用户<id>」。
// **绝不使用真实姓名**——即使 nickname 为空也不行。
func profileDisplayName(nickname string, userID int64) string {
	if n := strings.TrimSpace(nickname); n != "" {
		return n
	}
	return placeholderName(userID)
}

// placeholderName 生成不可反查真实身份的占位名。
func placeholderName(userID int64) string {
	return fmt.Sprintf("用户%d", userID)
}

// 编译期断言。
var _ feed.ProfileProvider = (*pgProfileProvider)(nil)

// CollegeAndMajor 返回用户的学院与专业。
//
// 用户不存在或字段为空时返回空串而不是错误：
// 画像缺失是**正常情况**（新用户、未同步教务），
// 此时应当走纯冷启动先验，而不是让推荐接口失败。
func (p *pgProfileProvider) CollegeAndMajor(ctx context.Context, userID int64) (string, string, error) {
	const q = `SELECT college, major FROM user_profiles WHERE user_id = $1`
	var college, major string
	err := p.pool.QueryRow(ctx, q, userID).Scan(&college, &major)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("feed: 读用户画像失败：%w", err)
	}
	return college, major, nil
}

// memoryKeywordProvider 是关键词表的内存实现（无 PG 时用）。
//
// 内置一份最小映射：川农的主要学院与专业的常见叫法。
// 这**不是**完整词表——完整词表应放 feed_major_keywords 表由运维补。
// 内置这些只是为了让没有数据库的环境（本地开发、单测）也能跑通逻辑。
type memoryKeywordProvider struct {
	byMajor map[string][]feed.MajorKeyword
}

func newMemoryKeywordProvider() *memoryKeywordProvider {
	return &memoryKeywordProvider{byMajor: defaultMajorKeywords()}
}

func (p *memoryKeywordProvider) KeywordsForMajor(_ context.Context, major string) ([]feed.MajorKeyword, error) {
	return p.byMajor[major], nil
}

// defaultMajorKeywords 是内置的专业→关键词映射。
//
// 只覆盖几个高频专业，关键是**让逻辑可验证**；
// 生产环境用 feed_major_keywords 表覆盖它。
func defaultMajorKeywords() map[string][]feed.MajorKeyword {
	return map[string][]feed.MajorKeyword{
		"数据科学与大数据技术": {
			{Keyword: "数据", Weight: 1.0},
			{Keyword: "大数据", Weight: 1.0},
			{Keyword: "计算机", Weight: 0.8},
			{Keyword: "编程", Weight: 0.8},
		},
		"计算机科学与技术": {
			{Keyword: "计算机", Weight: 1.0},
			{Keyword: "编程", Weight: 0.9},
			{Keyword: "程序设计", Weight: 0.8},
		},
		"信息管理与信息系统": {
			{Keyword: "信息", Weight: 1.0},
			{Keyword: "管理", Weight: 0.8},
		},
		"园艺": {
			{Keyword: "园艺", Weight: 1.0},
			{Keyword: "植物", Weight: 0.7},
		},
		"动物医学": {
			{Keyword: "动物", Weight: 1.0},
			{Keyword: "兽医", Weight: 1.0},
		},
		"食品科学与工程": {
			{Keyword: "食品", Weight: 1.0},
			{Keyword: "营养", Weight: 0.7},
		},
		"林学": {
			{Keyword: "林学", Weight: 1.0},
			{Keyword: "森林", Weight: 0.8},
		},
		"风景园林": {
			{Keyword: "园林", Weight: 1.0},
			{Keyword: "景观", Weight: 0.8},
		},
	}
}

// pgKeywordProvider 从 feed_major_keywords 表读关键词，表为空时回退内置词表。
type pgKeywordProvider struct {
	repo   KeywordSource
	fallbk *memoryKeywordProvider
}

// KeywordSource 是「按专业读关键词」的最小接口（由 store.PGKeywordRepo 实现）。
//
// 定义成接口而不是直接用 store 的具体类型：装配层不该被 store 的实现细节绑住，
// 单测也能塞假实现。
type KeywordSource interface {
	KeywordsForMajor(ctx context.Context, major string) ([]feed.MajorKeyword, error)
}

// KeywordsForMajor 先查表，表里没有该专业时用内置词表兜底。
//
// 为什么兜底：表可能还没被运维填过（新部署环境），
// 此时让所有用户都拿不到关键词会让冷启动完全失效。
func (p *pgKeywordProvider) KeywordsForMajor(ctx context.Context, major string) ([]feed.MajorKeyword, error) {
	if p.repo != nil {
		kws, err := p.repo.KeywordsForMajor(ctx, major)
		if err == nil && len(kws) > 0 {
			return kws, nil
		}
		// 查询出错或表里没有：不报错，走兜底。
	}
	if p.fallbk == nil {
		return nil, nil
	}
	return p.fallbk.KeywordsForMajor(ctx, major)
}

// 编译期断言。
var _ feed.KeywordProvider = (*pgKeywordProvider)(nil)
var _ feed.KeywordProvider = (*memoryKeywordProvider)(nil)
