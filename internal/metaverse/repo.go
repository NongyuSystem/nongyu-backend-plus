package metaverse

import (
	"context"
	"errors"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("metaverse: 记录不存在")

// Repo 是元宇宙元数据的持久层抽象（PG 实现与内存回落共用）。
type Repo interface {
	// 地图与版本
	GetMapByKey(ctx context.Context, mapKey string) (Map, error)
	GetMapByID(ctx context.Context, mapID int64) (Map, error)
	GetMapVersion(ctx context.Context, mapID int64, version int) (MapVersion, error)
	PublishMapVersion(ctx context.Context, mapID int64, manifestJSON string, publishedBy *int64, spawn Vec3, bounds Bounds) (MapVersion, error)

	// 房间
	ListRooms(ctx context.Context, roomType RoomType) ([]Room, error)
	GetRoomByKey(ctx context.Context, roomKey string) (Room, error)
	GetPersonalRoomByOwner(ctx context.Context, ownerUserID int64) (Room, error)
	CreateRoom(ctx context.Context, r Room) (Room, error)
	UpdateRoom(ctx context.Context, roomKey string, title string, visibility Visibility, passwordHash *string) (Room, error)

	// 皮肤
	UpsertAvatar(ctx context.Context, a Avatar) (Avatar, error)
	ListAvatarsByUser(ctx context.Context, userID int64) ([]Avatar, error)
	GetAvatarBySHA(ctx context.Context, sha string) (Avatar, error)
	GetCurrentAvatar(ctx context.Context, userID int64) (Avatar, error)
	SetCurrentAvatar(ctx context.Context, userID int64, sha string) (Avatar, error)
	RejectAvatar(ctx context.Context, avatarID int64) (Avatar, error)
}
