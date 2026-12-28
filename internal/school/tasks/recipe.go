package tasks

// 配方下发（P2）：告诉客户端「去请求哪些地址」才能拿到 EOL 的作业数据。
//
// 与 school/jiaowu 的 cache_miss 同构——客户端是纯执行器，后端只下发
// 地址 + 凭据 + 解析器名，不自己出站抓取（决策②：纯客户端轮询）。
//
// ## 为什么是 steps[] 两段式而不是扁平的 recipes[]
//
// 拿任务需要先知道 classid，而 classid 只能从课程页解析出来。
// 因此客户端要跑两趟：
//
//	step1  GET /Students/Default.cshtml       → 解析出 classId 列表
//	step2  GET /Students/ClassTasks?classid=… → 按 step1 的结果重复 N 次
//
// 扁平结构表达不了「step2 要按 step1 的结果重复」这个依赖，
// 所以用带 purpose / repeatFor 的 steps。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"nongyu-backend-plus/internal/school"
)

// gatewayTicketCookieName 是 WebVPN 网关会话票的 cookie 名。
//
// 与 school/jiaowu/webvpn.go 里的常量保持一致（那里未导出，故此处重复定义）。
// 改网关产品或换域名时两处都要改——这条注释就是提醒。
const gatewayTicketCookieName = "wengine_vpn_ticketwebvpn_sicau_edu_cn"

// EOL 平台的固定地址。主机段由 school.Encode 负责加密，这里存明文原址。
const (
	eolCoursesPath = "/Students/Default.cshtml"
	eolTasksPath   = "/Students/ClassTasks"
)

// 解析器名（版本化）。
//
// 版本号必须随解析规则变更而递增：客户端按名字选解析逻辑，
// 后端改了规则却复用旧名字，会让老客户端用旧逻辑解析新页面而静默出错。
const (
	ParserCourses    = "eol_courses_v1"
	ParserClassTasks = "eol_class_tasks_v1"
)

// recipe 相关错误。
var (
	ErrTicketUnavailable = errors.New("tasks: 网关票不可用")
	ErrEncodeFailed      = errors.New("tasks: 编码地址失败")
)

// TicketProvider 是取网关票的窄接口。
//
// 为什么不让 tasks 直接依赖 school/jiaowu：
//   - jiaowu 是教务域，tasks 是任务板域，两者没有业务关系；
//   - 直接依赖会把「取票」这个横切能力耦合进业务包，测试也要连带起 jiaowu。
//
// 由装配层把 jiaowu 的取票能力适配成这个接口即可（见 app 层）。
type TicketProvider interface {
	// GatewayTicket 返回该用户的网关票；没有可用票时返回 ErrNoTicket。
	GatewayTicket(ctx context.Context, userID int64) (string, error)
}

// ErrNoTicket 由 TicketProvider 实现返回，表示用户还没交票或票已过期。
var ErrNoTicket = errors.New("tasks: 用户没有可用的网关票")

// Cookie 是下发给客户端的一条 cookie。
type Cookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// RecipeStep 是一步配方。
type RecipeStep struct {
	Step    int    `json:"step"`
	Purpose string `json:"purpose"`
	Parser  string `json:"parser"`

	// Address 是编码后的完整地址（step1 用）。
	Address string `json:"address,omitempty"`
	// AddressTemplate 含 {classId} 占位（step2 用）。
	AddressTemplate string `json:"addressTemplate,omitempty"`
	// RepeatFor 指明这一步要按哪一步的结果重复。
	RepeatFor string `json:"repeatFor,omitempty"`

	Method  string   `json:"method"`
	Cookies []Cookie `json:"cookies"`
}

// RecipesResponse 是 GET /school/tasks/recipes 的响应。
type RecipesResponse struct {
	// NeedSync 告诉客户端「现在值得跑一趟」。
	// false 时客户端可直接用本地缓存展示，不必发请求（省流量与电）。
	NeedSync bool   `json:"needSync"`
	Reason   string `json:"reason,omitempty"`

	Semester string       `json:"semester,omitempty"`
	Steps    []RecipeStep `json:"steps,omitempty"`

	// Mode 是本次地址形态：vpn（经网关）或 direct（校内直连）。
	// EOL 校外必须走 vpn，但保留字段以便日后校内直连优化。
	Mode string `json:"mode,omitempty"`

	// Session 表示凭据状态：ok / unavailable。
	// unavailable 时客户端应引导用户重新登录 WebVPN，而不是干等。
	Session string `json:"session"`
}

// 会话状态常量。
const (
	SessionOK          = "ok"
	SessionUnavailable = "unavailable"
)

// needSync 的策略常量。
//
// 为什么不每次都要同步：客户端可能在短时间内反复进任务板页面，
// 每次都跑两趟请求既费流量又给学校服务器添压力。
const (
	// syncInterval 是常规同步间隔。
	syncInterval = 6 * time.Hour
	// urgentWindow 内若有截止，则缩短为 urgentInterval。
	urgentWindow   = 24 * time.Hour
	urgentInterval = 1 * time.Hour
)

// Recipes 组装配方下发。
//
// 它**只组地址、不抓页面**：所有网络请求由客户端执行。
func (s *Service) Recipes(ctx context.Context, userID int64, semester string) (RecipesResponse, error) {
	if userID == 0 {
		return RecipesResponse{}, errors.New("tasks: Recipes 需要 userID")
	}

	resp := RecipesResponse{
		Semester: strings.TrimSpace(semester),
		Mode:     "vpn",
	}

	now := s.now()

	// ① 先判定要不要同步——不需要时连票都不用取，避免无谓的出站。
	need, reason, err := s.shouldSync(ctx, userID, now)
	if err != nil {
		return resp, err
	}
	resp.NeedSync = need
	resp.Reason = reason

	// 记录「下发过配方」的时刻，用于下次判定。
	if need {
		if st, err := s.store.SyncState(ctx, userID); err == nil {
			t := now
			st.UserID = userID
			st.LastRecipeAt = &t
			_ = s.store.SaveSyncState(ctx, st)
		}
	}

	if !need {
		// 不需要同步时不下发步骤，客户端直接用本地缓存。
		return resp, nil
	}

	// ② 取网关票。取不到时明确告知 unavailable，而不是下发打不开的地址。
	if s.tickets == nil {
		resp.Session = SessionUnavailable
		return resp, nil
	}
	ticket, err := s.tickets.GatewayTicket(ctx, userID)
	if err != nil || strings.TrimSpace(ticket) == "" {
		resp.Session = SessionUnavailable
		return resp, nil
	}
	resp.Session = SessionOK

	cookies := []Cookie{{Name: gatewayTicketCookieName, Value: ticket}}

	// ②.5 预热 EOL 的 CAS 会话（可选）：
	// EOL 只认自己的 ASP.NET 会话 Cookie，单带网关票请求编码后的 EOL 地址会
	// 302 到 /LoginCAS。预热成功就把 EOL 会话 Cookie 下发，并改走 EOL 直连地址
	// （实测 eol.sicau.edu.cn 校内外均可直连）；失败则保留旧的编码地址 + 网关票。
	directEOL := false
	if s.eolWarmer != nil {
		warmCtx, cancel := context.WithTimeout(ctx, eolWarmTimeout)
		eolCookies, werr := s.eolWarmer(warmCtx, ticket)
		cancel()
		if werr == nil && len(eolCookies) > 0 {
			cookies = eolCookies
			directEOL = true
			resp.Mode = "direct"
		}
	}

	// ③ step1：课程列表（用于枚举 classId）
	var coursesAddr, tasksTemplate string
	if directEOL {
		coursesAddr = eolOrigin + eolCoursesPath
		tasksTemplate = eolOrigin + eolTasksPath + "?classid={classId}"
	} else {
		coursesAddr, err = school.Encode(eolOrigin + eolCoursesPath)
		if err != nil {
			return resp, fmt.Errorf("%w：%v", ErrEncodeFailed, err)
		}
		// ④ step2：任务列表（按 classId 重复）
		// 先用占位 classId 编码出模板，再把密文后的 classId 换回占位符。
		//
		// 注意：WebVPN 只编码主机，path 与 query 保持明文，
		// 所以 {classId} 出现在 query 里可以被安全地当作模板使用。
		tasksTemplate, err = school.Encode(eolOrigin + eolTasksPath + "?classid={classId}")
		if err != nil {
			return resp, fmt.Errorf("%w：%v", ErrEncodeFailed, err)
		}
	}

	resp.Steps = []RecipeStep{
		{
			Step:    1,
			Purpose: "enumerate_courses",
			Parser:  ParserCourses,
			Address: coursesAddr,
			Method:  "GET",
			Cookies: cookies,
		},
		{
			Step:            2,
			Purpose:         "fetch_tasks",
			Parser:          ParserClassTasks,
			AddressTemplate: tasksTemplate,
			RepeatFor:       "step1.classIds",
			Method:          "GET",
			Cookies:         cookies,
		},
	}
	return resp, nil
}

// shouldSync 判断此刻是否值得让客户端跑一趟。
//
// 规则（按优先级）：
//  1. 从未同步过 → 必须同步
//  2. 有 24 小时内截止的未提交任务 → 高频同步（1 小时）
//  3. 距上次同步超过 6 小时 → 同步
//  4. 其余 → 不用
func (s *Service) shouldSync(ctx context.Context, userID int64, now time.Time) (bool, string, error) {
	st, err := s.store.SyncState(ctx, userID)
	if err != nil {
		return false, "", err
	}

	if st.LastSyncAt == nil {
		return true, "从未同步过", nil
	}

	// 临期任务优先：这类任务错过就没了，值得更频繁地查。
	items, err := s.store.List(ctx, userID, false)
	if err != nil {
		return false, "", err
	}
	for _, it := range items {
		if it.Status != StatusUnsubmitted || it.Deadline == nil {
			continue
		}
		left := it.Deadline.Sub(now)
		if left > 0 && left <= urgentWindow {
			if now.Sub(*st.LastSyncAt) >= urgentInterval {
				return true, "有 24 小时内截止的未交任务", nil
			}
			return false, "临期任务刚同步过，稍后再试", nil
		}
	}

	if now.Sub(*st.LastSyncAt) >= syncInterval {
		return true, "距上次同步已超过 6 小时", nil
	}
	return false, "数据仍然新鲜", nil
}
