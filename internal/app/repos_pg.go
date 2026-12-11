package app

import (
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	activitystore "nongyu-backend-plus/internal/content/activity/store"
	announcementstore "nongyu-backend-plus/internal/content/announcement/store"
	chatstore "nongyu-backend-plus/internal/content/chat/store"
	friendstore "nongyu-backend-plus/internal/content/friend/store"
	poststore "nongyu-backend-plus/internal/content/post/store"
	aboutstore "nongyu-backend-plus/internal/extras/about/store"
	apikeystore "nongyu-backend-plus/internal/extras/apikey/store"
	classroomstore "nongyu-backend-plus/internal/extras/classroom/store"
	releasestore "nongyu-backend-plus/internal/extras/release/store"
	trackstore "nongyu-backend-plus/internal/extras/track/store"
	messagestore "nongyu-backend-plus/internal/message/store"
	sitesstore "nongyu-backend-plus/internal/school/sites/store"
	skinstore "nongyu-backend-plus/internal/skin/store"
)

// newPGRepoBundle 构造全部业务域的 PostgreSQL 仓储。
// 调用方需保证 pg.Migrate 已执行且 pool 已 Ping 通过。
func newPGRepoBundle(pool *pgxpool.Pool, now func() time.Time) (repoBundle, error) {
	if pool == nil {
		// 调用方只在 pool 非 nil 时才走到这里；显式报错而不是返回空 bundle，
		// 因为空 bundle 会让业务域拿到 nil 仓储、在第一个请求时空指针。
		return repoBundle{}, errNilPool
	}
	return repoBundle{
		Announcements: announcementstore.NewAnnouncementPGRepo(pool, now),
		Posts:         poststore.NewPostPGRepo(pool, now),
		Messages:      messagestore.NewMessagePGRepo(pool, now),
		Track:         trackstore.NewTrackPGRepo(pool),
		Skins:         skinstore.NewSkinPGRepo(pool, now),
		Releases:      releasestore.NewReleasePGRepo(pool, now),
		Buildings:     classroomstore.NewBuildingPGRepo(pool, now),
		Maps:          classroomstore.NewMapPGRepo(pool, now),
		AMapKeys:      apikeystore.NewKeyPGRepo(pool),
		About:         aboutstore.NewAboutPGRepo(pool),
		Sites:         sitesstore.NewPGRepo(pool),
		Friends:       friendstore.NewFriendPGRepo(pool, now),
		Chat:          chatstore.NewChatPGRepo(pool, now),
		Activities:    activitystore.NewActivityPGRepo(pool, now),
		Mode:          storeModePostgres,
	}, nil
}

// errNilPool 是「要求 PG 但没给连接池」的错误。
//
// 单独定义而不是 fmt.Errorf 内联：装配层与测试都要判断这个条件，
// 用一个可比较的哨兵值比比对字符串可靠。
type nilPoolError struct{}

func (nilPoolError) Error() string {
	return "app: 要求 PostgreSQL 仓储但连接池为 nil（检查 DATABASE_URL 与 openPGPool）"
}

var errNilPool = nilPoolError{}
