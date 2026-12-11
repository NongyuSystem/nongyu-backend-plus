package app

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"nongyu-backend-plus/internal/content/activity"
	"nongyu-backend-plus/internal/content/announcement"
	"nongyu-backend-plus/internal/content/chat"
	"nongyu-backend-plus/internal/content/friend"
	"nongyu-backend-plus/internal/content/post"
	"nongyu-backend-plus/internal/extras/release"
	"nongyu-backend-plus/internal/extras/track"
	"nongyu-backend-plus/internal/message"
	"nongyu-backend-plus/internal/platform"
	"nongyu-backend-plus/internal/skin"

	activitystore "nongyu-backend-plus/internal/content/activity/store"
	announcementstore "nongyu-backend-plus/internal/content/announcement/store"
	chatstore "nongyu-backend-plus/internal/content/chat/store"
	friendstore "nongyu-backend-plus/internal/content/friend/store"
	poststore "nongyu-backend-plus/internal/content/post/store"
	"nongyu-backend-plus/internal/extras/about"
	aboutstore "nongyu-backend-plus/internal/extras/about/store"
	"nongyu-backend-plus/internal/extras/apikey"
	apikeystore "nongyu-backend-plus/internal/extras/apikey/store"
	"nongyu-backend-plus/internal/extras/classroom"
	classroomstore "nongyu-backend-plus/internal/extras/classroom/store"
	releasestore "nongyu-backend-plus/internal/extras/release/store"
	trackstore "nongyu-backend-plus/internal/extras/track/store"
	messagestore "nongyu-backend-plus/internal/message/store"
	"nongyu-backend-plus/internal/school/sites"
	sitesstore "nongyu-backend-plus/internal/school/sites/store"
	skinstore "nongyu-backend-plus/internal/skin/store"
)

// 本文件是「存储实现选择」的唯一决策点：按 DATABASE_URL 一次性决定所有业务域
// 走内存还是 Postgres（二选一，不允许混用，否则部分域持久化、部分域重启即丢）。

// storeMode 是运行期的存储模式。
type storeMode string

const (
	// storeModeMemory 是进程内存实现：重启即丢，仅限本地开发与测试。
	storeModeMemory storeMode = "memory"
	// storeModePostgres 是真实持久化。
	storeModePostgres storeMode = "postgres"
)

// repoBundle 汇总所有业务域的仓储实例。
type repoBundle struct {
	Announcements announcement.Repo
	Posts         post.Repo
	Messages      message.Repo
	Track         track.Repo
	Skins         skin.Repo
	// Releases 是应用发布（安卓安装包版本与包体，Spec #80）。
	Releases release.Repo
	// Buildings 是教室楼栋（含路线的读写）。
	Buildings classroom.Repo
	// Maps 是校区底图（含像素↔经纬度换算参数，规格 §6.1）。
	Maps classroom.MapRepo
	// AMapKeys 是高德密钥池（存密文）。
	AMapKeys apikey.Repo
	// About 是「关于农屿」四块内容（版本历史 / 荣誉 / 人员 / 协议条款）。
	About about.Repo
	// Sites 是校内网站清单（name/url + cookie 步骤）。
	Sites sites.Repo
	// Friends 是好友关系与拉黑。
	Friends friend.Repo
	// Chat 是实时聊天会话与消息。
	Chat chat.Repo
	// Activities 是农屿活动与动态临时表。
	Activities activity.Repo
	// Mode 供日志与 /status 报告「现在到底用的哪套」。
	// 这个值必须如实反映实现，否则运维会误以为数据在库里。
	Mode storeMode
}

// newRepoBundle 按配置构造全部业务域的仓储；pool 为 nil 时全走内存，非 nil 时全走 PG。
func newRepoBundle(pool *pgxpool.Pool, now func() time.Time) (repoBundle, error) {
	if pool == nil {
		return repoBundle{
			Announcements: announcementstore.NewAnnouncementMemoryRepo(now),
			Posts:         poststore.NewPostMemoryRepo(now),
			Messages:      messagestore.NewMessageMemoryRepo(now),
			Track:         trackstore.NewTrackMemoryRepo(),
			Skins:         skinstore.NewSkinMemoryRepo(now),
			Releases:      releasestore.NewReleaseMemoryRepo(now),
			Buildings:     classroomstore.NewBuildingMemoryRepo(now),
			Maps:          classroomstore.NewMapMemoryRepo(now),
			AMapKeys:      apikeystore.NewKeyMemoryRepo(),
			About:         aboutstore.NewAboutMemoryRepo(),
			Sites:         sitesstore.NewMemoryRepo(),
			Friends:       friendstore.NewFriendMemoryRepo(now),
			Chat:          chatstore.NewChatMemoryRepo(now),
			Activities:    activitystore.NewActivityMemoryRepo(now),
			Mode:          storeModeMemory,
		}, nil
	}

	// PG 路径：构造失败直接返回错误（装配期失败优于带着坏依赖上线）。
	b, err := newPGRepoBundle(pool, now)
	if err != nil {
		return repoBundle{}, err
	}
	return b, nil
}

// openPGPool 在配了 DATABASE_URL 时开连接池并探测连通性。
//
// 返回 (nil, nil) 表示未配置——调用方据此走内存实现。
// 配了但连不上则返回错误：**不能静默降级成内存**，
// 那会让「生产环境看起来正常、实际一条数据都没落库」。
func openPGPool(ctx context.Context, cfgDSN string) (*pgxpool.Pool, error) {
	if cfgDSN == "" {
		return nil, nil
	}
	// **显式设池容量与语句超时**。
	//
	// 不设时的默认值坑：
	//   - MaxConns 默认 max(4, NumCPU)——8 核机器只有 8 条连接。而鉴权
	//     中间件每个已认证请求打 2 次 DB，等于同时只能服务 4 个请求；
	//     并发一上来全部堆在池上排队，直到 30s WriteTimeout 集体 504，
	//     表现为「服务假死但进程还活着」。
	//   - 没有 statement_timeout 时，一条慢查询会一直占着连接不释放，
	//     把上面那个小池子迅速耗尽。
	//
	// 取值依据：HTTP 并发上限约等于「池容量 / 每请求查询数」。给到 25 条
	// 可支撑约 12 个并发鉴权请求；配合下面 5s 的语句超时，最坏情况下
	// 连接会被快速释放，不会出现无限排队。
	//
	// 注意 MaxConns 必须小于数据库的 max_connections（PG 默认 100），
	// 且要为运维/迁移工具留余量——25 是保守值。
	connCfg, err := pgxpool.ParseConfig(cfgDSN)
	if err != nil {
		return nil, fmt.Errorf("app: Postgres 连接串解析失败：%w", err)
	}
	connCfg.MaxConns = 25
	connCfg.MinConns = 2
	// 连接最长存活与空闲回收：避免长期连接被中间设备静默掐断后仍被复用。
	connCfg.MaxConnLifetime = time.Hour
	connCfg.MaxConnIdleTime = 15 * time.Minute
	// 取连接的最长等待：池满时不要无限等，快速失败让上层返回 503
	// 而不是让请求挂到 HTTP WriteTimeout。
	connCfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"

	pool, err := pgxpool.NewWithConfig(ctx, connCfg)
	if err != nil {
		return nil, fmt.Errorf("app: Postgres 连接池创建失败：%w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("app: Postgres 不可达：%w", err)
	}
	return pool, nil
}

// 编译期确认：内存实现确实满足各域接口（防止接口漂移后工厂悄悄返回错类型）。
var (
	_ announcement.Repo = (*announcementstore.AnnouncementMemoryRepo)(nil)
	_ post.Repo         = (*poststore.PostMemoryRepo)(nil)
	_ message.Repo      = (*messagestore.MessageMemoryRepo)(nil)
	_ track.Repo        = (*trackstore.TrackMemoryRepo)(nil)
	_ skin.Repo         = (*skinstore.SkinMemoryRepo)(nil)
	_                   = platform.MemoryObjectStore{}
)
