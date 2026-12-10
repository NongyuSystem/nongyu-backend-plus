# Spec：好友与实时聊天

> effort ⑧「好友 / 实时聊天」（2026-12）。落点：`internal/content/friend`、`internal/content/chat`、`migrations/0019_friend_chat.sql`、`internal/app/social_wiring.go`。
> 术语见 [GLOSSARY.md](../../GLOSSARY.md)「好友与聊天」节。

## 1. 范围

| 在范围内 | 不在范围内（留给后续） |
| --- | --- |
| 好友申请 / 同意 / 拒绝 / 撤回、好友列表、删除好友、拉黑 | 好友分组、备注名、通讯录匹配、好友推荐 |
| 好友间单聊、群聊（建群 / 拉人 / 踢人 / 退群 / owner 转让） | 群公告、禁言、管理员角色（只有 owner 与 member）、入群申请 |
| 文本消息、图片消息；已读位置、已读回执、未读数 | 语音 / 视频 / 文件、消息撤回、消息编辑、表情回应、@ 提及 |
| WebSocket 实时收发；断线后按 `seq` 补发；跨实例广播 | 离线推送（复用 `push_devices` 另做）、在线状态（presence）、「正在输入」 |

## 2. 两个域如何协作

好友域与聊天域**互不 import**（README 架构约束第 1 条）。唯一的耦合点是一个注入函数：

```
chat.Options.CanChat  =  friend.Service.CanInteract   // 在 internal/app/social_wiring.go 接线
```

`CanInteract(a, b)` = 互为好友 **且** 任一方向都没有拉黑。聊天域在以下时刻调用它，而不是只在建会话时调一次：

- 打开单聊、建群时拉人、群里加人；
- **单聊每次发送**——所以删好友 / 拉黑后立刻不能再发，但历史仍可读。

好友申请与同意通过 `notify` 编排层派生为通知（`SourceDomain="friend"`），与帖子 / 公告同一条异步旁路。

## 3. 好友域

### 3.1 状态机

```mermaid
stateDiagram-v2
    [*] --> pending: 发申请
    pending --> accepted: 收件人同意（同事务写两行 friendships）
    pending --> rejected: 收件人拒绝
    pending --> canceled: 申请人撤回 / 任一方拉黑对方
    pending --> accepted: 对方也向我发过申请 → 自动同意
```

### 3.2 规则

- 不能加自己；目标用户不存在 → `recipient_not_found`。
- 任一方向拉黑 → `forbidden`，文案统一为「无法添加该用户」，**不透露是谁拉黑了谁**。
- 已是好友、同方向已有待处理申请 → `conflict`（后者落到部分唯一索引上，并发也只会成功一条）。
- 对方已向我发过待处理申请时，我再向对方发申请 = 直接同意，不产生第二条。
- 同意 / 拒绝 / 撤回：非本人的申请一律 `not_found`（不区分「不存在」与「不是你的」，防探测）；已处理过 → `conflict`。
- 拉黑是**原子**的：写拉黑行、删双向好友、作废双方之间所有待处理申请。取消拉黑幂等，不会自动恢复好友。
- 申请附言 ≤ 100 个字符（rune）；发申请按用户限频。

### 3.3 端点（均需会话）

| 方法与路径 | 说明 |
| --- | --- |
| `POST /friends/requests` | `{toUserId, message}`；自动同意时返回 200 且 `autoAccepted:true` |
| `GET /friends/requests?direction=incoming\|outgoing&status=pending` | 游标分页 `{items,next}` |
| `POST /friends/requests/:id/accept` · `.../reject` | 收件人操作 |
| `DELETE /friends/requests/:id` | 申请人撤回 |
| `GET /friends` · `DELETE /friends/:userId` | 好友列表 / 删除好友 |
| `GET /friends/blocks` · `PUT\|DELETE /friends/blocks/:userId` | 拉黑名单 / 拉黑 / 取消拉黑 |

好友项只含 `{userId, createdAt}`，**不联查用户画像**，画像由客户端按 `userId` 另查（避免好友域依赖身份域）。

## 4. 聊天域

### 4.1 模型

- **会话**：`direct`（两人之间至多一个，`direct_key="<小id>:<大id>"` 唯一）或 `group`（≤ 200 人）。
- **消息**：`text`（1–2000 字符）或 `image`（`attachmentKey` + 可选说明 ≤ 200 字符）。
- **`seq`**：会话内单调递增，由 `last_seq` 计数器原子分配，是排序、翻页、已读位置的**唯一依据**，不用时间戳（时钟会回拨、同刻会撞）。
- **已读位置** `last_read_seq` 属于成员：`未读数 = last_seq − last_read_seq`；发送者发消息时其已读位置同事务推进到该条。
- 成员退出 / 被移除即物理删除成员行：失去访问权限，同时失去历史可见性。

### 4.2 发送

1. 必须是会话成员，否则 `not_found`。
2. 单聊重新校验 `CanChat`，不通过 → `forbidden`。
3. 校验内容；图片的 `attachmentKey` 必须以 `chat/<发送者id>/` 开头（**归属靠 key 前缀，无状态**，不靠进程内 map，多实例 / 重启都成立），且对象真实存在。
4. `clientMsgId`（≤ 64 字节）幂等：同会话同发送者重复提交返回已有那条，**不重复落库、不重复投递**。
5. 落库成功后才发布实时事件。实时只是通知，**消息以库为准**。

### 4.3 实时通道

```mermaid
flowchart LR
    C1["客户端 A"] -- "WS: send" --> S1["实例 1: Service.Send"]
    S1 --> DB[("Postgres: 落库并分配 seq")]
    S1 -- "Publish {to, event}" --> BUS{{"Bus: Redis Pub/Sub 或进程内"}}
    BUS --> H1["实例 1 Hub"]
    BUS --> H2["实例 2 Hub"]
    H1 -- "仅持有连接的用户" --> C1
    H2 -- "仅持有连接的用户" --> C2["客户端 B"]
```

- Service **从不直接写本地连接**，一律经 Bus；每个实例订阅后只投递给**本进程持有连接**的用户。单进程（内存总线）与多实例（Redis）走同一条代码路径，行为一致。
- 未配 `REDIS_ADDR` 时退化为进程内总线并**显式告警**——此时多实例部署会丢跨实例实时推送（消息不丢，客户端重连 Sync 可补）。
- Redis Pub/Sub 是 at-most-once。丢一次推送的后果仅是「晚到」：客户端断线重连后调用 `GET /chat/conversations/:id/messages?afterSeq=` 补齐。
- Hub 每连接一个 64 长度的发送队列；队列满视为慢客户端，**主动断开**而不是阻塞发布方。
- 每用户最多 5 条连接，超出踢最老的；单连接最长存活 30 分钟，到期以 `1001 reauth` 关闭，让客户端用新令牌重连（会话可能已被吊销，长连接不会自己发现）。
- 服务端每 30 秒 Ping，10 秒无响应断开。

### 4.4 WebSocket 协议（`GET /chat/ws`，`Authorization: Bearer <token>` 握手）

客户端 → 服务端：

```json
{"type":"ping"}
{"type":"send","conversationId":12,"kind":"text","body":"你好","clientMsgId":"c-1"}
{"type":"send","conversationId":12,"kind":"image","attachmentKey":"chat/7/ab12.png","clientMsgId":"c-2"}
{"type":"read","conversationId":12,"seq":34}
```

服务端 → 客户端：

```json
{"type":"message","conversationId":12,"message":{"id":..,"seq":35,"senderId":9,"kind":"text","body":"..","createdAt":".."}}
{"type":"read","conversationId":12,"userId":9,"seq":35}
{"type":"conversation","conversationId":12,"reason":"created|members_changed|removed"}
{"type":"ack","clientMsgId":"c-1","message":{...}}
{"type":"error","code":"forbidden","message":"..","clientMsgId":"c-1"}
{"type":"pong"}
```

> [!NOTE]
> 握手靠 `Authorization` 头，面向原生 Android 客户端。浏览器的 `WebSocket` API 无法设置该头，如将来要支持 Web 端，需另行设计一次性 ticket，不要把长期令牌放进 URL。

### 4.5 端点（均需会话）

`POST /chat/attachments`（multipart `file`，jpeg / png / gif / webp，≤ 5 MB）· `POST /chat/conversations/direct` · `POST /chat/conversations/group` · `GET /chat/conversations` · `GET /chat/conversations/:id` · `POST /chat/conversations/:id/members` · `DELETE /chat/conversations/:id/members/:userId`（`userId` 为自己即退群）· `GET /chat/conversations/:id/messages?beforeSeq|afterSeq`（二者互斥）· `POST /chat/conversations/:id/messages`（HTTP 发送，与 WS `send` 同语义）· `POST /chat/conversations/:id/read` · `GET /chat/unread-count` · `GET /chat/ws`。

图片消息读出时带 5 分钟 TTL 的预签名 `attachmentUrl`；URL 只随「成员可见的消息」下发。

## 5. 已知边界

- 好友列表不含用户画像；会话列表同理，只给 `peerId` / 成员 `userId`。
- 无离线推送与在线状态；客户端靠重连 + Sync + 未读数。
- 被踢出 / 删好友后，已签发的图片预签名 URL 在 5 分钟内仍可用（短 TTL 是刻意的）。
- WebSocket 连接内不会感知会话被吊销，靠 30 分钟强制重连兜底。
- 未配 Redis 时多实例实时推送不跨实例（见 4.3）。
