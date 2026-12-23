package metaverse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

// GinUserIDFunc 从 Gin 上下文提取当前登录用户 ID。
type GinUserIDFunc func(c *gin.Context) (int64, bool)

// Register 注册用户侧 HTTP 与 WebSocket 路由（均需会话鉴权）。
func Register(engine *gin.Engine, svc *Service, userIDOf GinUserIDFunc) {
	g := engine.Group("/metaverse")
	// 地图与分块下载
	g.GET("/maps/:mapKey/manifest", handleGetManifest(svc, userIDOf))
	g.GET("/maps/:mapKey/chunks/:chunkId", handleGetChunk(svc, userIDOf))

	// 皮肤模型上传/切换/下载
	g.POST("/avatars", handleUploadAvatar(svc, userIDOf))
	g.PUT("/avatars/current", handleSwitchAvatar(svc, userIDOf))
	g.GET("/avatars/me", handleListMyAvatars(svc, userIDOf))
	g.GET("/avatars/:sha256/model", handleGetAvatarModel(svc, userIDOf))

	// 房间列表与个人房间
	g.GET("/rooms", handleListRooms(svc, userIDOf))
	g.POST("/rooms/personal", handleEnsurePersonalRoom(svc, userIDOf))
	g.PATCH("/rooms/:roomKey", handleUpdatePersonalRoom(svc, userIDOf))

	// WebSocket 长连接
	g.GET("/ws", handleWS(svc, userIDOf))
}

// RegisterAdmin 注册管理端路由（挂在 adminGroup 下）。
// 注意：本仓 assemble_domains.go 的 adminGroup 前缀是 "/"，因此这里显式包含 "/admin/metaverse"。
func RegisterAdmin(admin *gin.RouterGroup, svc *Service, adminIDOf GinUserIDFunc) {
	g := admin.Group("/admin/metaverse")
	g.POST("/maps/:mapKey/chunks", handleAdminUploadChunk(svc))
	g.POST("/maps/:mapKey/publish", handleAdminPublishMap(svc, adminIDOf))
	g.POST("/avatars/:id/reject", handleAdminRejectAvatar(svc))
}

func requireUser(c *gin.Context, userIDOf GinUserIDFunc) (int64, bool) {
	if userIDOf == nil {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "未登录"))
		return 0, false
	}
	id, ok := userIDOf(c)
	if !ok || id <= 0 {
		apperr.WriteGin(c, apperr.Errorf(apperr.CodeUnauthorized, "未登录"))
		return 0, false
	}
	return id, true
}

func handleGetManifest(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := requireUser(c, userIDOf); !ok {
			return
		}
		m, mv, err := svc.GetMapManifest(c.Request.Context(), c.Param("mapKey"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		etag := fmt.Sprintf(`"%s-v%d"`, m.MapKey, mv.Version)
		if c.GetHeader("If-None-Match") == etag {
			c.Status(http.StatusNotModified)
			return
		}
		c.Header("ETag", etag)
		c.Header("Cache-Control", "private, max-age=0, must-revalidate")
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(mv.ManifestJSON))
	}
}

func handleGetChunk(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := requireUser(c, userIDOf); !ok {
			return
		}
		rc, meta, err := svc.OpenMapChunk(c.Request.Context(), c.Param("mapKey"), c.Param("chunkId"), c.Query("hash"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer rc.Close()

		c.Header("Content-Type", "model/gltf-binary")
		if meta.Hash != "" {
			c.Header("ETag", fmt.Sprintf(`"%s"`, meta.Hash))
			c.Header("Cache-Control", "private, max-age=31536000, immutable")
		}
		if meta.Size > 0 {
			c.Header("Content-Length", strconv.FormatInt(meta.Size, 10))
		}
		c.Status(http.StatusOK)
		_, _ = io.Copy(c.Writer, rc)
	}
}

func handleUploadAvatar(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		fh, err := c.FormFile("file")
		if err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 file 文件"))
			return
		}
		if fh.Size > svc.maxAvatarBytes {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "皮肤文件超出上限（最大 %d 字节）", svc.maxAvatarBytes))
			return
		}
		f, err := fh.Open()
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, svc.maxAvatarBytes+1))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		setCurrent := c.DefaultPostForm("setCurrent", "true") != "false"
		av, err := svc.UploadAvatar(c.Request.Context(), uid, data, setCurrent)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, av)
	}
}

func handleSwitchAvatar(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		var req struct {
			SHA256 string `json:"sha256"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求 JSON 非法"))
			return
		}
		av, err := svc.SwitchAvatar(c.Request.Context(), uid, req.SHA256)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, av)
	}
}

func handleListMyAvatars(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		items, err := svc.ListMyAvatars(c.Request.Context(), uid)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		if items == nil {
			items = []Avatar{}
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func handleGetAvatarModel(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := requireUser(c, userIDOf); !ok {
			return
		}
		rc, av, err := svc.OpenAvatarModel(c.Request.Context(), c.Param("sha256"))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer rc.Close()

		c.Header("Content-Type", "model/gltf-binary")
		c.Header("ETag", fmt.Sprintf(`"%s"`, av.SHA256))
		c.Header("Cache-Control", "private, max-age=31536000, immutable")
		if av.SizeBytes > 0 {
			c.Header("Content-Length", strconv.FormatInt(av.SizeBytes, 10))
		}
		c.Status(http.StatusOK)
		_, _ = io.Copy(c.Writer, rc)
	}
}

func handleListRooms(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := requireUser(c, userIDOf); !ok {
			return
		}
		rt := RoomType(c.Query("type"))
		if rt != "" && rt != RoomTypePublic && rt != RoomTypePersonal {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "type 仅支持 public 或 personal"))
			return
		}
		items, err := svc.ListRooms(c.Request.Context(), rt)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items})
	}
}

func handleEnsurePersonalRoom(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		r, err := svc.EnsurePersonalRoom(c.Request.Context(), uid)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, r)
	}
}

func handleUpdatePersonalRoom(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		var req struct {
			Title      string     `json:"title"`
			Visibility Visibility `json:"visibility"`
			Password   *string    `json:"password"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求 JSON 非法"))
			return
		}
		r, err := svc.UpdatePersonalRoom(c.Request.Context(), uid, c.Param("roomKey"), req.Title, req.Visibility, req.Password)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, r)
	}
}

func handleAdminUploadChunk(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		chunkID := c.PostForm("chunkId")
		if chunkID == "" {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 chunkId"))
			return
		}
		priority, _ := strconv.Atoi(c.DefaultPostForm("priority", "0"))
		fh, err := c.FormFile("file")
		if err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "缺少 file 文件"))
			return
		}
		if fh.Size > svc.maxChunkBytes {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodePayloadTooLarge, "分块文件超出上限（最大 %d 字节）", svc.maxChunkBytes))
			return
		}
		f, err := fh.Open()
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, svc.maxChunkBytes+1))
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		meta, err := svc.UploadMapChunk(c.Request.Context(), c.Param("mapKey"), chunkID, data, priority)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusCreated, meta)
	}
}

func handleAdminPublishMap(svc *Service, adminIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		var adminID *int64
		if adminIDOf != nil {
			if id, ok := adminIDOf(c); ok && id > 0 {
				adminID = &id
			}
		}
		var req PublishMapRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "请求 JSON 非法"))
			return
		}
		mv, err := svc.PublishMapVersion(c.Request.Context(), c.Param("mapKey"), adminID, req)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, mv)
	}
}

func handleAdminRejectAvatar(svc *Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeValidationFailed, "皮肤 ID 非法"))
			return
		}
		av, err := svc.RejectAvatar(c.Request.Context(), id)
		if err != nil {
			apperr.WriteGin(c, err)
			return
		}
		c.JSON(http.StatusOK, av)
	}
}

// ── WebSocket 实时通道 ──────────────────────────────────────────

type wsClientFrame struct {
	Type         string      `json:"type"`
	RoomKey      string      `json:"roomKey,omitempty"`
	Password     string      `json:"password,omitempty"`
	Seq          int64       `json:"seq,omitempty"`
	State        EntityState `json:"state,omitempty"`
	Pos          Vec3        `json:"pos,omitempty"`
	RotY         float64     `json:"rotY,omitempty"`
	ActionID     string      `json:"actionId,omitempty"`
	Body         string      `json:"body,omitempty"`
	ClientMsgID  string      `json:"clientMsgId,omitempty"`
	TargetUserID int64       `json:"targetUserId,omitempty"`
}

type wsConn struct {
	ws        *websocket.Conn
	sendCh    chan []byte
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	done      chan struct{}
}

func newWSConn(parent context.Context, ws *websocket.Conn) *wsConn {
	ctx, cancel := context.WithCancel(parent)
	return &wsConn{
		ws:     ws,
		sendCh: make(chan []byte, DefaultWSSendQueue),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

func (c *wsConn) Send(payload []byte) bool {
	select {
	case c.sendCh <- payload:
		return true
	default:
		// 慢客户端主动断开，绝不阻塞房间 Tick 与广播方。
		c.Close("slow client")
		return false
	}
}

func (c *wsConn) Close(reason string) {
	c.closeOnce.Do(func() {
		c.cancel()
		go func() {
			_ = c.ws.Close(websocket.StatusGoingAway, reason)
		}()
	})
}

func (c *wsConn) writeLoop() {
	defer close(c.done)
	pingTicker := time.NewTicker(30 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case msg := <-c.sendCh:
			wctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
			err := c.ws.Write(wctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				c.Close("write failed")
				return
			}
		case <-pingTicker.C:
			pctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.Close("ping timeout")
				return
			}
		}
	}
}

func sendWSError(sink ClientSink, err error) {
	code := apperr.CodeValidationFailed
	msg := err.Error()
	if c, ok := apperr.CodeOf(err); ok {
		code = c
	}
	if m, ok := apperr.MessageOf(err); ok {
		msg = m
	}
	sink.Send(mustMarshal(map[string]any{
		"type":    "error",
		"code":    string(code),
		"message": msg,
	}))
}

func handleWS(svc *Service, userIDOf GinUserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		var rw http.ResponseWriter = c.Writer
		for {
			u, ok := rw.(interface{ Unwrap() http.ResponseWriter })
			if !ok {
				break
			}
			rw = u.Unwrap()
		}
		ws, err := websocket.Accept(rw, c.Request, &websocket.AcceptOptions{
			InsecureSkipVerify: false,
		})
		if err != nil {
			slog.Warn("元宇宙 WebSocket 握手失败", "userId", uid, "err", err)
			return
		}
		ws.SetReadLimit(DefaultWSReadLimitBytes)

		cn := newWSConn(c.Request.Context(), ws)
		go cn.writeLoop()
		defer func() {
			// 断线进入 30s 宽限期，不立即销毁座位。
			svc.Rooms().DisconnectUser(uid, cn)
			cn.Close("disconnect")
			<-cn.done
		}()

		lifeCtx, lifeCancel := context.WithTimeout(cn.ctx, DefaultMaxWSLifetime)
		defer lifeCancel()

		var (
			lastMoveAt time.Time
			lastChatAt time.Time
			badJSON    int
		)

		for {
			_, raw, err := ws.Read(lifeCtx)
			if err != nil {
				return
			}
			var f wsClientFrame
			if err := json.Unmarshal(raw, &f); err != nil {
				badJSON++
				sendWSError(cn, apperr.Errorf(apperr.CodeValidationFailed, "JSON 格式非法"))
				if badJSON >= 20 {
					cn.Close("too many bad frames")
					return
				}
				continue
			}
			badJSON = 0
			now := svc.clock.Now()

			switch f.Type {
			case "ping":
				cn.Send([]byte(`{"type":"pong"}`))

			case "join":
				snap, joined, rec, err := svc.JoinRoom(lifeCtx, uid, f.RoomKey, f.Password, cn)
				if err != nil {
					sendWSError(cn, err)
					continue
				}
				cn.Send(snap)
				if len(joined) > 0 {
					broadcastTo(rec, joined)
				}

			case "leave":
				svc.Rooms().LeaveUser(uid, "leave")

			case "move":
				// 限频：最多 20 msg/s（50ms 间隔）。
				if !lastMoveAt.IsZero() && now.Sub(lastMoveAt) < 40*time.Millisecond {
					continue
				}
				lastMoveAt = now
				a := svc.Rooms().RoomOfUser(uid)
				if a == nil {
					sendWSError(cn, apperr.Errorf(apperr.CodeNotFound, "当前不在房间内"))
					continue
				}
				if err := a.move(uid, f.Seq, f.State, f.Pos, f.RotY, f.ActionID, now); err != nil {
					sendWSError(cn, err)
				}

			case "emote":
				a := svc.Rooms().RoomOfUser(uid)
				if a == nil {
					sendWSError(cn, apperr.Errorf(apperr.CodeNotFound, "当前不在房间内"))
					continue
				}
				if err := a.emote(uid, f.ActionID); err != nil {
					sendWSError(cn, err)
				}

			case "chat":
				// 限频：最多 1 msg/s。
				if !lastChatAt.IsZero() && now.Sub(lastChatAt) < time.Second {
					sendWSError(cn, apperr.Errorf(apperr.CodeRateLimited, "发言过快，请稍后再试"))
					continue
				}
				lastChatAt = now
				frame, rec, err := svc.SendChat(lifeCtx, uid, f.Body, f.ClientMsgID)
				if err != nil {
					sendWSError(cn, err)
					continue
				}
				broadcastTo(rec, frame)

			case "kick":
				a := svc.Rooms().RoomOfUser(uid)
				if a == nil {
					sendWSError(cn, apperr.Errorf(apperr.CodeNotFound, "当前不在房间内"))
					continue
				}
				frame, rec, targetSink, err := a.kick(uid, f.TargetUserID, now)
				if err != nil {
					sendWSError(cn, err)
					continue
				}
				broadcastTo(rec, frame)
				if targetSink != nil {
					sendWSError(targetSink, apperr.Errorf(apperr.CodeForbidden, "你已被房主移出房间"))
				}

			default:
				sendWSError(cn, apperr.Errorf(apperr.CodeValidationFailed, "未知消息类型：%s", f.Type))
			}
		}
	}
}
