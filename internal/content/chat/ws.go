package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"nongyu-backend-plus/internal/apperr"
)

const (
	wsReadLimitBytes = 64 << 10 // 单帧上限 64KB，防大帧打爆内存
	wsMaxBadJSON     = 20       // 连续非法 JSON 达 20 次才断开，容忍偶发脏帧但不被无限刷
)

// clientFrame 是客户端 → 服务端 WebSocket 消息的信封。
type clientFrame struct {
	Type           string `json:"type"`
	ConversationID int64  `json:"conversationId,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Body           string `json:"body,omitempty"`
	AttachmentKey  string `json:"attachmentKey,omitempty"`
	ClientMsgID    string `json:"clientMsgId,omitempty"`
	Seq            int64  `json:"seq,omitempty"`
}

func wsHandler(svc *Service, hub *Hub, userIDOf UserIDFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Accept 前必须完成鉴权，未登录直接 401，不升级协议。
		me, ok := requireUser(c, userIDOf)
		if !ok {
			return
		}
		if hub == nil {
			apperr.WriteGin(c, apperr.Errorf(apperr.CodeNotFound, "实时推送未开启"))
			return
		}
		// 保持 InsecureSkipVerify=false（同源校验），不放开任意 Origin。
		// coder/websocket 会先 WriteHeader(101) 再 Hijack，而 gin.ResponseWriter 在已写状态头后会拒绝 Hijack，
		// 因此需要循环 Unwrap 出底层 http.ResponseWriter。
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
			slog.Warn("WebSocket 握手失败", "userId", me, "err", err)
			return
		}
		ws.SetReadLimit(wsReadLimitBytes)

		cn := hub.register(me, ws)
		if cn == nil {
			_ = ws.Close(websocket.StatusGoingAway, "server shutdown")
			return
		}
		defer func() {
			// 确保无论读循环因何退出，连接一定关闭且所有后台协程收尾完成再注销。
			cn.kill(websocket.StatusNormalClosure, "", false)
			<-cn.writerDone
			<-cn.killDone
			hub.unregister(cn)
		}()

		go cn.writeLoop()

		// 最长存活到达后以 1001 "reauth" 优雅关闭，强制客户端重连并重新走会话鉴权。
		lifeCtx, lifeCancel := context.WithTimeout(cn.ctx, hub.cfg.MaxLifetime)
		defer lifeCancel()
		stopReauth := context.AfterFunc(lifeCtx, func() {
			if cn.ctx.Err() == nil && lifeCtx.Err() == context.DeadlineExceeded {
				cn.kill(websocket.StatusGoingAway, "reauth", true)
			}
		})
		defer stopReauth()

		badJSON := 0
		for {
			_, raw, err := ws.Read(lifeCtx)
			if err != nil {
				return
			}
			var f clientFrame
			if err := json.Unmarshal(raw, &f); err != nil {
				badJSON++
				ef := errorFrame{
					Type:    EventError,
					Code:    string(apperr.CodeValidationFailed),
					Message: "JSON 格式非法",
				}
				if badJSON >= wsMaxBadJSON {
					cn.offerJSONAndClose(ef, websocket.StatusPolicyViolation, "too many invalid frames")
					<-cn.writerDone
					return
				}
				cn.offerJSON(ef)
				continue
			}
			badJSON = 0
			handleClientFrame(cn.ctx, svc, cn, f)
		}
	}
}

func handleClientFrame(ctx context.Context, svc *Service, cn *conn, f clientFrame) {
	switch f.Type {
	case "ping":
		cn.offerJSON(Event{Type: EventPong})
	case "send":
		msg, err := svc.Send(ctx, cn.uid, f.ConversationID, SendInput{
			Kind:          f.Kind,
			Body:          f.Body,
			AttachmentKey: f.AttachmentKey,
			ClientMsgID:   f.ClientMsgID,
		})
		if err != nil {
			sendFrameError(cn, err, f.ClientMsgID)
			return
		}
		cn.offerJSON(Event{
			Type:        EventAck,
			ClientMsgID: f.ClientMsgID,
			Message:     msg,
		})
	case "read":
		if _, err := svc.MarkRead(ctx, cn.uid, f.ConversationID, f.Seq); err != nil {
			sendFrameError(cn, err, "")
		}
	default:
		cn.offerJSON(errorFrame{
			Type:        EventError,
			Code:        string(apperr.CodeValidationFailed),
			Message:     "不支持的消息类型",
			ClientMsgID: f.ClientMsgID,
		})
	}
}

func sendFrameError(cn *conn, err error, clientMsgID string) {
	code, ok := apperr.CodeOf(err)
	if !ok {
		slog.Error("WebSocket 处理帧时发生内部错误", "userId", cn.uid, "err", err)
		cn.offerJSON(errorFrame{
			Type:        EventError,
			Code:        "internal",
			Message:     "服务内部错误",
			ClientMsgID: clientMsgID,
		})
		return
	}
	cn.offerJSON(errorFrame{
		Type:        EventError,
		Code:        string(code),
		Message:     err.Error(),
		ClientMsgID: clientMsgID,
	})
}
