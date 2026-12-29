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
//
// 发送与已读**只走这一条通道**：HTTP 那两条路径已移除（2026-12-14）。
// 理由：实时消息本来就以 WS 为主，留两条写路径要维护两份错误映射、
// 两份幂等语义，而收益只是「客户端可以不做 WS」——那类客户端
// 本来也收不到实时消息，等于只做了一半。
type clientFrame struct {
	Type           string `json:"type"`
	ConversationID int64  `json:"conversationId,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Body           string `json:"body,omitempty"`
	AttachmentKey  string `json:"attachmentKey,omitempty"`
	ClientMsgID    string `json:"clientMsgId,omitempty"`
	Seq            int64  `json:"seq,omitempty"`
	// SinceSeq 仅 type=sync 使用：返回该会话里 seq > sinceSeq 的消息。
	//
	// 断线重连后客户端发这个帧补齐断连期间的消息，**不必再走 HTTP**。
	// 传 0 表示从会话最早开始（客户端首次进入时用）。
	SinceSeq int64 `json:"sinceSeq,omitempty"`
	// Limit 仅 type=sync 使用：单次最多返回多少条（默认 100，上限 500）。
	Limit int `json:"limit,omitempty"`
	// MessageID 仅 type=recall 使用：要撤回的消息 id。
	//
	// 用 id 而不是 seq：seq 是会话内序号，但撤回是「某一条具体消息」的操作，
	// 客户端手上拿的是消息 id（渲染列表时每项的 id）。
	MessageID int64 `json:"messageId,omitempty"`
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
			InsecureSkipVerify:   false,
			CompressionMode:      websocket.CompressionContextTakeover,
			CompressionThreshold: 256,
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
	case "sync":
		// 断线重连补发：把 seq > sinceSeq 的消息一次性带回。
		//
		// 这是**替代 HTTP 拉取**的路径。之前客户端要靠
		// GET /messages?afterSeq= 补齐，现在同一条 WS 就能做完，
		// 客户端不需要为「补发」再维护一套 HTTP 调用与重试。
		handleSyncFrame(ctx, svc, cn, f)
	case "recall":
		// 撤回一条自己发的消息（2 分钟内）。
		//
		// 无论 `changed` 与否都回一个 recall 事件：
		//   - changed=true 时服务层已广播给全体成员（含自己），这里不再重复发
		//   - changed=false（早已撤回，幂等调用）时**不广播**，所以要在这里
		//     回给请求者——否则客户端收不到任何响应会一直等（另一台设备
		//     刚撤回时就是这个情况）。
		v, changed, err := svc.Recall(ctx, cn.uid, f.ConversationID, f.MessageID)
		if err != nil {
			sendFrameError(cn, err, f.ClientMsgID)
			return
		}
		if !changed {
			cn.offerJSON(Event{
				Type:           EventRecall,
				ConversationID: f.ConversationID,
				Message:        v,
			})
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

// handleSyncFrame 处理 type=sync：断线重连后补齐断连期间的消息。
//
// ## 为什么补发走 WS 而不是 HTTP
//
// 之前客户端靠 GET /messages?afterSeq= 补齐。但那条路径要客户端
// 自己维护「哪些会话需要补、补到哪、失败怎么重试」，而且补发与
// 实时消息走两条通道，顺序无法保证——补发的旧消息可能晚于
// 新推的实时消息到达，客户端要自己做去重与排序。
//
// 现在补发与实时都在这条 WS 上，服务端保证：
//   - 补发响应先入队，之后到达的实时消息排在它后面；
//   - 客户端按 seq 排序即可，不需要跨通道协调。
func handleSyncFrame(ctx context.Context, svc *Service, cn *conn, f clientFrame) {
	msgs, hasMore, lastSeq, err := svc.SyncPage(ctx, cn.uid, f.ConversationID, f.SinceSeq, f.Limit)
	if err != nil {
		sendFrameError(cn, err, "")
		return
	}
	cn.offerJSON(syncFrame{
		Type:           EventSync,
		ConversationID: f.ConversationID,
		Messages:       msgs,
		HasMore:        hasMore,
		LastSeq:        lastSeq,
	})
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
	// message 用干净的提示语（不含「code: 」前缀）——与 HTTP 侧 WriteGin 同口径。
	msg, ok := apperr.MessageOf(err)
	if !ok || msg == "" {
		msg = "请求无法完成"
	}
	cn.offerJSON(errorFrame{
		Type:        EventError,
		Code:        string(code),
		Message:     msg,
		ClientMsgID: clientMsgID,
	})
}
