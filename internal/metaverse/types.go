// Package metaverse 实现「农屿元宇宙（3D 房间与实时同步）」业务域。
//
// 设计规格见 docs/specs/spec-农屿元宇宙.md。
// 本包不 import 其他业务域（friend / chat / identity / skin），
// 跨域能力（好友校验、敏感词审核）一律通过 Options 函数注入。
package metaverse

import (
	"context"
	"encoding/json"
	"time"
)

// RoomType 房间类型。
type RoomType string

const (
	RoomTypePublic   RoomType = "public"
	RoomTypePersonal RoomType = "personal"
)

// Visibility 个人房间可见性。
type Visibility string

const (
	VisibilityPublic   Visibility = "public"
	VisibilityFriends  Visibility = "friends"
	VisibilityPassword Visibility = "password"
	VisibilityPrivate  Visibility = "private"
)

// RoomStatus 房间记录状态。
type RoomStatus string

const (
	RoomStatusActive   RoomStatus = "active"
	RoomStatusArchived RoomStatus = "archived"
)

// AvatarStatus 皮肤模型审核状态。
type AvatarStatus string

const (
	AvatarStatusActive   AvatarStatus = "active"
	AvatarStatusRejected AvatarStatus = "rejected"
)

// EntityState 实体状态机状态。
type EntityState string

const (
	StateIdle         EntityState = "idle"
	StateWalking      EntityState = "walking"
	StateRunning      EntityState = "running"
	StateSitting      EntityState = "sitting"
	StateEmoting      EntityState = "emoting"
	StateReconnecting EntityState = "reconnecting"
)

// 默认参数常量。
const (
	DefaultMaxPlayers        = 15
	DefaultMaxOnline         = 100
	DefaultTickInterval      = 100 * time.Millisecond // 10Hz 合帧广播
	DefaultGracePeriod       = 30 * time.Second       // 断线保留座位宽限期
	DefaultEmptyIdlePersonal = 60 * time.Second       // 个人房空房回收延迟
	DefaultEmptyIdlePublic   = 2 * time.Minute        // 公共房空房回收延迟
	DefaultKickBanTTL        = 5 * time.Minute        // 被踢后禁止再次进入时长
	DefaultRecentChatsLimit  = 20                     // 进房回放最近聊天数
	DefaultMaxChatLen        = 200                    // 单条聊天最大字符数
	DefaultMaxAvatarBytes    = 5 << 20                // 皮肤 .glb 最大 5 MiB
	DefaultMaxChunkBytes     = 20 << 20               // 地图分块 .glb 最大 20 MiB
	DefaultMaxSpeedPerSec    = 12.0                   // 反作弊速率上限（单位/秒）
	DefaultMaxWSLifetime     = 30 * time.Minute       // WS 最长存活，到期 1001 reauth
	DefaultWSSendQueue       = 64                     // 单连接发送缓冲长度
	DefaultWSReadLimitBytes  = 64 << 10               // 单帧上限 64KB
)

// Vec3 三维坐标。
type Vec3 [3]float64

// Bounds 地图合法坐标包围盒。
type Bounds struct {
	MinX float64 `json:"minX"`
	MaxX float64 `json:"maxX"`
	MinY float64 `json:"minY"`
	MaxY float64 `json:"maxY"`
	MinZ float64 `json:"minZ"`
	MaxZ float64 `json:"maxZ"`
}

// DefaultBounds 返回默认包围盒。
func DefaultBounds() Bounds {
	return Bounds{
		MinX: -100, MaxX: 100,
		MinY: -20, MaxY: 100,
		MinZ: -100, MaxZ: 100,
	}
}

// Contains 判断坐标是否在包围盒内。
func (b Bounds) Contains(p Vec3) bool {
	return p[0] >= b.MinX && p[0] <= b.MaxX &&
		p[1] >= b.MinY && p[1] <= b.MaxY &&
		p[2] >= b.MinZ && p[2] <= b.MaxZ
}

// Map 地图主记录。
type Map struct {
	ID             int64     `json:"id"`
	MapKey         string    `json:"mapKey"`
	DisplayName    string    `json:"displayName"`
	CurrentVersion int       `json:"currentVersion"`
	Spawn          Vec3      `json:"spawn"`
	Bounds         Bounds    `json:"bounds"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// MapVersion 地图版本清单记录（ManifestJSON 原样透传）。
type MapVersion struct {
	ID           int64     `json:"id"`
	MapID        int64     `json:"mapId"`
	Version      int       `json:"version"`
	ManifestJSON string    `json:"manifestJson"`
	PublishedBy  *int64    `json:"publishedBy,omitempty"`
	PublishedAt  time.Time `json:"publishedAt"`
}

// ChunkMeta 清单里的单个分块元信息。
type ChunkMeta struct {
	ChunkID       string `json:"chunkId"`
	Hash          string `json:"hash"`
	Size          int64  `json:"size"`
	Priority      int    `json:"priority"` // 0=出生点核心优先，1=远景后台加载
	TriangleCount int    `json:"triangleCount,omitempty"`
	ObjectKey     string `json:"objectKey,omitempty"`
}

// MapManifest 地图版本清单。
type MapManifest struct {
	MapKey  string      `json:"mapKey"`
	Version int         `json:"version"`
	Spawn   Vec3        `json:"spawn"`
	Bounds  Bounds      `json:"bounds"`
	Chunks  []ChunkMeta `json:"chunks"`
}

// Room 房间元数据。
type Room struct {
	ID           int64      `json:"id"`
	RoomKey      string     `json:"roomKey"`
	RoomType     RoomType   `json:"roomType"`
	MapID        int64      `json:"mapId"`
	MapKey       string     `json:"mapKey"`
	OwnerUserID  *int64     `json:"ownerUserId,omitempty"`
	Title        string     `json:"title"`
	Visibility   Visibility `json:"visibility"`
	PasswordHash string     `json:"-"`
	MaxPlayers   int        `json:"maxPlayers"`
	Status       RoomStatus `json:"status"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

// RoomView 对客户端返回的房间列表项（附带实时在线人数）。
type RoomView struct {
	RoomKey     string     `json:"roomKey"`
	RoomType    RoomType   `json:"roomType"`
	MapKey      string     `json:"mapKey"`
	OwnerUserID *int64     `json:"ownerUserId,omitempty"`
	Title       string     `json:"title"`
	Visibility  Visibility `json:"visibility"`
	HasPassword bool       `json:"hasPassword"`
	OnlineCount int        `json:"onlineCount"`
	MaxPlayers  int        `json:"maxPlayers"`
	Active      bool       `json:"active"`
}

// Avatar 用户皮肤模型元数据。
type Avatar struct {
	ID            int64        `json:"id"`
	UserID        int64        `json:"userId"`
	SHA256        string       `json:"sha256"`
	ObjectKey     string       `json:"objectKey"`
	SizeBytes     int64        `json:"sizeBytes"`
	TriangleCount int          `json:"triangleCount"`
	Status        AvatarStatus `json:"status"`
	IsCurrent     bool         `json:"isCurrent"`
	CreatedAt     time.Time    `json:"createdAt"`
}

// RoomProp 预留：个人房间家具摆放项。
type RoomProp struct {
	PropID    string          `json:"propId"`
	ModelID   string          `json:"modelId"`
	Transform json.RawMessage `json:"transform"`
}

// EntitySnapshot 下发给客户端的实体快照。
type EntitySnapshot struct {
	UserID     int64       `json:"userId"`
	Seq        int64       `json:"seq"`
	State      EntityState `json:"state"`
	Pos        Vec3        `json:"pos"`
	RotY       float64     `json:"rotY"`
	ActionID   string      `json:"actionId,omitempty"`
	AvatarHash string      `json:"avatarHash,omitempty"`
}

// ChatBubble 房间内临时聊天记录。
type ChatBubble struct {
	UserID      int64     `json:"userId"`
	Body        string    `json:"body"`
	ClientMsgID string    `json:"clientMsgId,omitempty"`
	SentAt      time.Time `json:"sentAt"`
}

// CanVisitFriendFunc 校验 viewerID 是否可访问 ownerID 的仅好友个人房间。
type CanVisitFriendFunc func(ctx context.Context, viewerID, ownerID int64) (bool, error)

// CheckTextFunc 敏感词审核回调。返回 blocked=true 时拒发该聊天消息。
type CheckTextFunc func(ctx context.Context, text string) (blocked bool, hitWord string)
