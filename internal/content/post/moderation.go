package post

// 帖子机器审核：发帖时用**前缀树（Trie / DFA）**匹配词库，命中则存为待审。
//
// ## 为什么用前缀树而不是逐词 strings.Contains
//
// 词库是数万条量级（见 migrations/0031）。逐词扫描是 O(词数 × 文本长)，
// 一篇 5000 字的帖子配上 3 万词库就是 1.5 亿次字符比较——每次发帖都这么干，
// 明显不可接受。
//
// 前缀树把复杂度降到 O(文本长)：从每个位置出发沿树走，走不动就换下一个
// 起点。文本多长就扫多少遍，与词库大小无关。
//
// 这也是 DFA 的实现方式：树本身就是「状态转移表」，节点即状态。
//
// ## 为什么命中即待审，不是直接拒绝
//
// 词库必然有误判（正常词包含敏感子串、专业术语、引用他人言论）。
// 直接拒绝的后果是用户内容丢失且无法申诉；存为待审则：
//   - 内容还在，作者能在「我的帖子」看到并知道原因；
//   - 管理员复核后可以放行，误判可挽回。
//
// 这与 feed 的抽样核对是同一个思路：**误判不能变成不可逆事故**。
//
// ## 为什么 fail-open
//
// 审核器不可用（词库为空、加载失败）时**放行**，不拦截。
// 这与 schema 校验的 fail-closed 相反，因为代价不同：
//   - 格式校验失败只是拒一条坏数据，保守是对的；
//   - 审核器失败若拦截，就是全站发不出帖——比漏掉几条违规内容严重得多。
//
// 漏掉的由 feed 的事后抽样核对兜底（review_status），不是无防护。
//
// ## 只查标题与正文
//
// detail 里的结构化字段（教师姓名、课程名）不参与审核：
// 那些是客观标识（"高等数学" 不该因为词库里有"数学"被拦），
// 且长度短、语义明确，误判代价高而收益低。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ModerationResult 是一次机器审核的结果。
type ModerationResult struct {
	// Status 是判定后的帖子状态：published 或 pending。
	Status string
	// Reason 是命中说明（给用户与管理员看）；未命中为空串。
	Reason string
	// Hit 是命中的词（**仅内部排查用，绝不进任何对外响应**）。
	//
	// 把它暴露给用户等于告诉对方「怎么改才能绕过」，那是帮倒忙。
	Hit string
}

// Moderator 是机器审核器。
//
// 只依赖接口不绑具体实现：装配层注入词库实现，测试可注入任意替身。
type Moderator interface {
	// Check 审核一条待发帖内容，返回判定结果。
	//
	// 实现**不应返回错误**：审核器故障时自行决定放行还是待审，
	// 而不是把错误抛给发帖链路（发帖不该因为审核器抖动而失败）。
	Check(title, body string) ModerationResult
}

// 帖子状态闭集（与 migrations/0030 的 CHECK 一致）。
const (
	// StatusPublished 对外可见。默认值。
	StatusPublished = "published"
	// StatusPending 机器命中待审：作者可见、管理端可见，公开列表与信息流不可见。
	StatusPending = "pending"
	// StatusRejected 人工拒绝：仅管理端可见。
	//
	// 刻意不用它做机器判定的结果——机器误判不该让作者连自己的内容都看不到。
	StatusRejected = "rejected"
)

// ModerationWord 是一条敏感词记录（域内定义，store 实现它）。
//
// 定义在域内而不是复用 store 的类型：本仓分层约定是
// 「域根定义接口与实体，store 提供实现」，域根 import store 是反向依赖。
type ModerationWord struct {
	ID       int64
	Word     string
	Category string
	Enabled  bool
	Source   string
	// CreatedAt / UpdatedAt 仅 PG 实现填充；内存实现给零值。
	// 带时间是为了排查「这个词是什么时候加的」——词库变更影响全站发帖行为，
	// 出了问题要知道时间线。
	CreatedAt time.Time
	UpdatedAt time.Time
}

// 敏感词存储的哨兵错误。
var (
	// ErrWordExists 表示同一个词已存在。
	ErrWordExists = errors.New("post: 敏感词已存在")
	// ErrWordNotFound 表示词不存在。
	ErrWordNotFound = errors.New("post: 敏感词不存在")
)

// ModerationWordRepo 是敏感词库的存储契约。
type ModerationWordRepo interface {
	// ListEnabled 返回全部启用词的词面（供构建前缀树）。
	ListEnabled(ctx context.Context) ([]string, error)
	// List 返回全部词（含停用），供管理端展示。
	List(ctx context.Context) ([]ModerationWord, error)
	// Create 新增一条。词已存在时返回 ErrWordExists。
	Create(ctx context.Context, w ModerationWord) (ModerationWord, error)
	// SetEnabled 启停一条。不存在返回 ErrWordNotFound。
	SetEnabled(ctx context.Context, id int64, enabled bool) error
	// Delete 物理删除一条。
	Delete(ctx context.Context, id int64) error
}

// ValidStatus 判断 status 是否是合法取值。
//
// 用于校验请求参数：非法值若直接传给底层，SQL 会静默返回空列表，
// 管理员看到的是「没有待审帖」而不是「参数写错了」——这种错得不明显
// 的失败最难排查。
func ValidStatus(s string) bool {
	switch s {
	case StatusPublished, StatusPending, StatusRejected:
		return true
	}
	return false
}

// trieNode 是前缀树的一个节点。
//
// 用 map[rune]*trieNode 而不是 [26]*trieNode：中文词是 Unicode 码点，
// 数组下标方案只适用于英文字母。
type trieNode struct {
	children map[rune]*trieNode
	// terminal 为真表示从根到本节点的路径构成一个完整词。
	terminal bool
	// word 存完整词，命中时直接取用（省去回溯拼串）。
	word string
}

func newTrieNode() *trieNode {
	return &trieNode{children: make(map[rune]*trieNode, 4)}
}

// TrieModerator 是基于前缀树的审核器。
//
// 匹配规则（从宽到严，命中任一即待审）：
//  1. 原文直接匹配（已规范化小写）；
//  2. 去掉空白与常见分隔符后再匹配一次——挡住「敏 感 词」「敏-感-词」
//     这类简单绕过。
//
// 刻意**不做**同音字/拼音/形近字匹配：那需要额外词典且误判率显著上升，
// 而本仓的定位是「拦住明显违规，剩下的交人工」，不是「做到无法绕过」。
type TrieModerator struct {
	root *trieNode
	// count 是词条数（仅用于日志与自检）。
	count int
}

// NewTrieModerator 用给定的词表构造前缀树。
//
// 空词表返回 nil（表示「不启用审核」）：调用方据此跳过审核，
// 而不是让每条帖都走一遍空树。
func NewTrieModerator(words []string) *TrieModerator {
	root := newTrieNode()
	count := 0
	for _, w := range words {
		w = normalizeWord(w)
		if w == "" {
			continue
		}
		// 建树时也走规范化版本：词库里的词与待匹配文本用同一套规则，
		// 否则「Ａ Ｂ」这种全角+空格的词永远匹配不上。
		w = stripSeparators(w)
		if w == "" {
			continue
		}
		insertWord(root, w)
		count++
	}
	if count == 0 {
		return nil
	}
	return &TrieModerator{root: root, count: count}
}

// insertWord 把一个词插入树中。
func insertWord(root *trieNode, word string) {
	cur := root
	for _, r := range word {
		next, ok := cur.children[r]
		if !ok {
			next = newTrieNode()
			cur.children[r] = next
		}
		cur = next
	}
	cur.terminal = true
	cur.word = word
}

// 编译期确认。
var _ Moderator = (*TrieModerator)(nil)

// Check 实现 Moderator。
//
// 两遍扫描：先原文，再「去分隔符」版本。任一遍命中即返回。
func (m *TrieModerator) Check(title, body string) ModerationResult {
	if m == nil || m.root == nil {
		return ModerationResult{Status: StatusPublished}
	}

	raw := normalizeWord(title + "\n" + body)
	if hit := m.scan(raw); hit != "" {
		return ModerationResult{
			Status: StatusPending,
			Reason: "内容包含需要人工复核的词汇",
			Hit:    hit,
		}
	}

	// 第二遍：抹掉空白与分隔符，挡「敏 感 词」这类绕过。
	compact := stripSeparators(raw)
	if compact != raw {
		if hit := m.scan(compact); hit != "" {
			return ModerationResult{
				Status: StatusPending,
				Reason: "内容包含需要人工复核的词汇",
				Hit:    hit,
			}
		}
	}

	return ModerationResult{Status: StatusPublished}
}

// scan 在文本中找第一个命中的词，找不到返回空串。
//
// 算法：从每个位置 i 出发，沿树尽量往下走；走到 terminal 就是命中。
// 复杂度 O(n × L)，其中 L 是词的最大长度（实际很短，通常 < 10），
// 与词库规模无关——这正是前缀树相对逐词扫描的价值。
func (m *TrieModerator) scan(text string) string {
	if text == "" {
		return ""
	}
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		cur := m.root
		for j := i; j < len(runes); j++ {
			next, ok := cur.children[runes[j]]
			if !ok {
				break
			}
			cur = next
			if cur.terminal {
				return cur.word
			}
		}
	}
	return ""
}

// Count 返回树里的词条数（自检/日志用）。
func (m *TrieModerator) Count() int {
	if m == nil {
		return 0
	}
	return m.count
}

// normalizeWord 把词/文本规范化成同一形态：小写 + 去首尾空白。
//
// 必须两边都用它，否则「Apple」与「apple」会各自建树、各自匹配。
func normalizeWord(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// stripSeparators 去掉空白与常见分隔符，用于挡「敏 感 词」这类简单绕过。
//
// 只处理 ASCII 标点与 Unicode 空白：全角符号与更多变体交给人工复核，
// 逐字符归一化的收益远小于它的复杂度和误判风险。
func stripSeparators(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '-', '_', '.', '*', '|', '/', '\\', '~', '+', '=', ',', '，', '、', '。':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// moderateOrPublish 是「审核器缺失即放行」的统一入口。
//
// 所有调用方都该用它而不是直接调 Moderator.Check：
// 这样 fail-open 只在一个地方实现，不会有人漏掉 nil 判断。
func moderateOrPublish(m Moderator, title, body string) ModerationResult {
	if m == nil {
		return ModerationResult{Status: StatusPublished}
	}
	res := m.Check(title, body)
	if res.Status == "" {
		// 实现返回了零值：按放行处理，而不是让空状态进库。
		return ModerationResult{Status: StatusPublished}
	}
	return res
}

// ModeratorCache 是「词库 → 前缀树」的缓存。
//
// 为什么需要缓存：每次发帖都从库里拉数万词并重建树是不可接受的
// （一次构建约几十毫秒 + 一次全表查询）。但词库又会变，
// 所以需要一个「什么时候重建」的判据。
//
// 这里用**显式失效**：管理端增删改词后调 Invalidate，
// 下次 Check 时懒重建。不用 TTL 是因为：
//   - TTL 到期重建的时机不可控，可能在流量高峰；
//   - 管理员加完词希望立刻生效，等 TTL 会让人怀疑「是不是没生效」。
type ModeratorCache struct {
	mu    sync.RWMutex
	built *TrieModerator
	// stale 为真表示「需要重建」，但 built 仍可用。
	//
	// 为什么不用 built=nil 表示失效：那样一旦重建失败（库抖了），
	// 旧树就丢了，审核会整个停掉。用独立标记才能做到
	// 「失效后先沿用旧树，重建成功再替换」。
	stale  bool
	loader func() ([]string, error)
	// onError 在加载失败时调用（记日志），失败时沿用旧树或放行。
	onError func(error)
}

// NewModeratorCache 构造缓存。loader 从库里读词表。
func NewModeratorCache(loader func() ([]string, error)) *ModeratorCache {
	return &ModeratorCache{loader: loader}
}

// SetErrorHandler 注入加载失败的回调（通常是记日志）。
func (c *ModeratorCache) SetErrorHandler(fn func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onError = fn
}

// Invalidate 标记缓存需要重建，下次 Check 时懒重建。
//
// 刻意**不清空 built**：只打 stale 标记。这样即使紧接着重建失败
// （库抖了），旧树仍然可用，审核不会整个停掉。
//
// 不在这里同步重建：管理端批量加词时，逐条重建是浪费。
// 懒重建把成本摊到「下一次真正需要审核」的时刻。
func (c *ModeratorCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stale = true
}

// current 返回当前可用的树，必要时懒重建。
func (c *ModeratorCache) current() *TrieModerator {
	c.mu.RLock()
	built, stale := c.built, c.stale
	c.mu.RUnlock()
	if built != nil && !stale {
		return built
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// 双检：可能在等锁期间别人已经重建好了。
	if c.built != nil && !c.stale {
		return c.built
	}
	if c.loader == nil {
		return c.built
	}
	words, err := c.loader()
	if err != nil {
		// 加载失败：**沿用旧树**（若有），否则放行。
		//
		// 不清 stale：下次请求还会再试，直到成功为止。
		// 这样库恢复后审核自动恢复，不需要人工干预。
		if c.onError != nil {
			c.onError(err)
		}
		return c.built
	}
	c.built = NewTrieModerator(words)
	c.stale = false
	return c.built
}

// Check 实现 Moderator：走缓存里的树。
func (c *ModeratorCache) Check(title, body string) ModerationResult {
	tree := c.current()
	if tree == nil {
		// 没有可用词库 = 不审核（fail-open），理由见文件头。
		return ModerationResult{Status: StatusPublished}
	}
	return tree.Check(title, body)
}

// 编译期确认。
var _ Moderator = (*ModeratorCache)(nil)
