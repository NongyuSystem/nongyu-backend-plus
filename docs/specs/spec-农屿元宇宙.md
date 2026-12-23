# Spec：农屿元宇宙（3D 房间与实时同步）

> effort ⑩「农屿元宇宙（3D）」（2026-12）。落点（待实施）：`internal/metaverse/`、`migrations/0048_metaverse.sql`、`internal/app/metaverse_wiring.go`。
> 客户端技术栈：Android 原生 `filament-android` + `filament-utils-android` + `gltfio-android`（统一 glTF 2.0 / `.glb`）。

## 1. 目标与范围

支撑**最多 100 人同时在线**、**单房 ≤ 15 人**的 3D 校园/浮岛元宇宙空间，核心能力包括：

| 在范围内（P0–P2） | 不在范围内（留给后续） |
| --- | --- |
| 地图底图分块清单与 `.glb` 资源下发（全量 + 局部增量更新通知，客户端按 `sha256` 缓存） | 60Hz 强物理对抗、帧同步回滚、服务端完整 3D 碰撞引擎 |
| 用户 3D 皮肤模型（`.glb`）上传校验、MinIO 存储、按 `hash` 分发与广播 | 跨平台 Web 端（如未来支持 Web 端，WS 鉴权另设一次性 ticket） |
| WebSocket 长连接、房间生命周期（公共房弹性分线 + 个人房间，逻辑常驻、运行态懒加载与空房回收） | 语音通话（WebRTC）、视频流、复杂群组角色体系 |
| 服务端权威用户状态机 + 10Hz 合帧广播 + 断线宽限期恢复 | 多实例房间自动迁移（本期假设单实例承载 100 人在线） |
| 房间内实时聊天（公屏/头顶气泡，限频 + 敏感词过滤 + 内存最近 N 条回放） | 聊天消息永久落库（若后续需要历史记录，复用 `internal/content/chat`） |
| 为「个人房间摆家具」预留独立叠加层契约（JSON 物件列表 + 共享 `.glb` 模型库） | 家具商城、交易系统、多人协作编辑同一房间家具 |

## 2. 总体架构与协议分工

**核心决策：不引入 Netty，不把大二进制资源塞进 WebSocket。**

本仓 Go 1.26 + `github.com/coder/websocket` + Gin + Postgres + Redis + MinIO 完全覆盖 100 人在线规模，直接复用 `internal/content/chat` 的 Hub/连接治理模式与 `internal/skin` / `internal/classroom` 的 `ObjectStore` 流式代理模式。

```mermaid
flowchart LR
    C["Android 客户端<br/>(Filament + gltfio)"] -- "HTTP(S): 清单 / .glb / 上传 / 房间查询" --> API["Gin HTTP Handler"]
    API --> OS["platform.ObjectStore<br/>(MinIO / 内存回落)"]
    API --> DB[("Postgres<br/>地图版本 / 房间 / 皮肤元数据")]
    C -- "WS: /metaverse/ws<br/>控制 + 状态 + 聊天" --> HUB["Metaverse Hub"]
    HUB <--> RM["RoomManager<br/>(懒加载 + 空房回收)"]
    RM <--> R1["RoomActor: plaza-1<br/>(10Hz Tick)"]
    RM <--> R2["RoomActor: personal-42<br/>(10Hz Tick)"]
```

- **HTTP（资源与元数据面）**：地图清单、`.glb` 分块下载、皮肤上传/下载、房间列表与创建。全部走 `platform.ObjectStore` 后端流式代理（`Get`）与后端中转校验上传（`Put`），不暴露 MinIO 到公网，且支持 `ETag` / `If-None-Match` 与本地 `sha256` 缓存。
- **WebSocket（实时信令与状态面）**：进退房、用户状态同步、地图更新通知、皮肤变更通知、房间聊天。**大文件绝不走 WS**，防止队头阻塞移动与聊天帧。
- **帧编码**：
  - 控制信令、通知、聊天：JSON 文本帧（便于调试，与 `/chat/ws` 一致）。
  - 高频位置/朝向/状态帧：P0 先走 JSON；若后续实测带宽偏高，同一条 WS 连接内切换为 **Binary 帧 + 定长结构 / Protobuf**（`go.mod` 间接依赖已有 `google.golang.org/protobuf`）。

## 3. 域协作与隔离约束

遵循本仓架构约束：`internal/metaverse` **不直接 import** `friend` / `chat` / `identity` / `skin` 等其他业务域。所需跨域能力一律通过 `Options` 函数注入，在 `internal/app/metaverse_wiring.go` 接线：

```go
metaverse.Options{
    // 用于「仅好友可进」的个人房间校验（复用 friend.Service.CanInteract）
    CanVisitFriend: func(ctx context.Context, viewerID, ownerID int64) (bool, error),
    // 用于房间聊天敏感词校验（复用现有 moderation 词库）
    CheckText:      func(ctx context.Context, text string) (blocked bool, hitWord string),
}
```

## 4. 地图与资源层（管理员偶尔改图 + 未来个人家具）

### 4.1 两层解耦模型

从第一天就把静态场景与动态家具拆成两层，避免互相干扰：

1. **底图层（Static Map）**：管理员发布的 3D 场景分块 `.glb` 包，按 `mapId` + `mapVersion` 版本化管理。
2. **家具层（Room Props Overlay，预留）**：个人房间摆放的家具仅以 JSON 数组存库（`[{propId, modelId, pos, rot, scale}]`），客户端按 `modelId` 复用本地缓存的共享 `.glb` 实例，**永远不修改底图 `.glb`**。

### 4.2 增量更新与客户端缓存

用 **「全局版本号 `mapVersion` + 分块清单 `manifest` + 内容 `sha256`」** 替代单纯的补丁序列，天然幂等且不依赖服务端记住每个客户端漏了哪些更新：

- 管理员上传新分块并发布新版本后，服务端生成新 `manifest`（含 `mapVersion` 与每个分块的 `chunkId`、`sha256`、`size`、`priority`、`triangleCount`）。
- 服务端向该地图内的在线房间广播轻量通知：
  - **全量更新**：`{"type":"map_update","mapId":"campus","scope":"all","mapVersion":12}`
  - **局部更新**：`{"type":"map_update","mapId":"campus","scope":"chunks","mapVersion":12,"changed":["c_0_1","c_1_2"],"removed":["c_3_3"]}`
- 客户端收到通知（或重连对账发现 `mapVersion` 不一致）后，拉取最新 `manifest`，**逐块比对本地缓存的 `sha256`**，只下载缺失或变更的 `.glb`。
- **分优先级冷启动**：`priority = 0`（出生点与基础碰撞块）优先加载渲染，`priority = 1`（远景/装饰块）后台异步加载，避免首进场景长时间白屏。

### 4.3 皮肤模型（`.glb`）上传与分发

- 客户端上传单个 `.glb` 文件 → 服务端中转校验：
  - 魔数校验：前 4 字节必须为 `glTF`（`0x46546C67`），版本 `2`；
  - 大小限制：≤ 5 MiB（具体阈值通过配置注入，便于调优）；
  - 可选结构校验：解析 JSON chunk，限制最大贴图分辨率（≤ 1024×1024，或嵌入图大小）、材质数与总顶点数上限，防恶意高模拖垮同房手机 GPU。
- 对象键：`metaverse/avatars/{userId}/{sha256}.glb`（按内容哈希命名，天然去重、不可变、可强缓存）。
- 若该用户当前在房间内且切换了皮肤，服务端广播 `{"type":"avatar_changed","userId":7,"avatarHash":"..."}`；其他客户端先查本地缓存，未命中再走 HTTP 下载，**加载中或失败时回落默认小人模型**。

### 4.4 Filament / gltfio 客户端约定（备忘）

- 统一使用单文件 `.glb`，手机端无需解压 zip。
- 客户端需对公共家具与皮肤模型按 `sha256` 做**引用计数缓存 + 分帧加载**，无人引用时再释放 `FilamentAsset`，避免频繁 GC/GPU OOM。

## 5. 房间生命周期（逻辑常驻、运行态懒加载 + 空房回收）

| 房间类型 | 入口 / 元数据 | 运行态（`RoomActor`） | 扩容 / 回收策略 |
| --- | --- | --- | --- |
| **公共房间**（如 `plaza`） | 固定配置，列表始终展示 `plaza-1` | **懒创建**：首位玩家进房时启动 goroutine 与 10Hz Ticker | 公共主线达阈值（12–15 人，默认上限 15）自动溢出创建分线 `plaza-2`；**分线**空置 2–3 分钟后销毁并从列表移除；主线空置同样销毁运行态，仅保留列表入口 |
| **个人房间** | 存 Postgres，永久保留 | **懒创建**：有人进房时加载元数据（及未来家具列表）并启动 Actor | 最后一人彻底离开（含断线宽限期结束）+ 空闲 60 秒后销毁 Actor，释放内存 |

**并发安全红线**：

- `GetOrCreateRoom` 与 `CloseIfEmpty` 必须在 `RoomManager` 的同一把锁（或单线程协调器）内原子执行。
- Actor 真正退出前二次检查 `len(members) == 0 && len(gracePeers) == 0`，杜绝“刚关闭房间，下一毫秒进房指令打入已关闭 channel”。
- **人数上限原子校验**：并发抢座必须经 `RoomManager` / `RoomActor` 串行判定，严禁超过 `maxPlayers`（默认 15）。

**个人房间权限**：

- `visibility` 枚举：`public`（公开）、`friends`（仅互关好友，调用注入的 `CanVisitFriend`）、`password`（口令 hash 校验，使用安全哈希比对）、`private`（仅房主）。
- 房主拥有踢人（`kick`）、改可见性/密码权限；被踢用户短时间内（如 5 分钟）禁止再次加入同一房间。

## 6. 服务端权威状态机与同步模型

### 6.1 实体状态机

```mermaid
stateDiagram-v2
    [*] --> idle: 进房（出生点）
    idle --> walking: 移动
    idle --> running: 冲刺
    idle --> sitting: 交互/坐下
    idle --> emoting: 播放动作表情
    walking --> idle: 停止
    walking --> running: 加速
    running --> walking: 减速
    running --> idle: 停止
    sitting --> idle: 起身
    emoting --> idle: 动作结束 / 移动打断
    idle --> reconnecting: WS 断开（宽限期 30s）
    walking --> reconnecting: WS 断开
    running --> reconnecting: WS 断开
    sitting --> reconnecting: WS 断开
    emoting --> reconnecting: WS 断开
    reconnecting --> idle: 宽限期内重连
    reconnecting --> [*]: 宽限期超时移出房间
```

- 服务端维护每个玩家的 `{userId, state, pos:[x,y,z], rotY, actionId, avatarHash, seq, updatedAt}`。
- 非法状态转移（如 `sitting` 直接跳 `running`）或越界坐标、超速位移（瞬移作弊）由服务端直接拒绝或回拉到上一个合法位置，并记录限流计数。

### 6.2 10Hz 合帧广播（Tick）

- `RoomActor` 不做“收一包发一包”，而是每 **100ms（10Hz）** 汇总本 Tick 内有变更的实体（dirty set），向房间内所有成员广播一帧 `state_batch`。
- 单房 ≤ 15 人，**P0 不做九宫格/AOI 裁剪**，直接房内全量广播；保留 AOI 接口接缝，将来单房扩到 50+ 人再启。
- 客户端在本地以 60fps 对收到的数据做线性插值（Lerp）与朝向球面插值（Slerp）。

### 6.3 断线宽限期与恢复

- WS 连接断开后，玩家状态转为 `reconnecting`，**保留座位 30 秒**（可配置）。
- 宽限期内重连进同一房间：立即下发 `room_snapshot`（全量成员状态 + 最新 `mapVersion` + 最近 20 条聊天 + 未来家具列表），避免状态丢失。
- 宽限期超时：移出房间、广播 `user_left`，若房间为空则进入空房回收倒计时。

## 7. 数据模型（`migrations/0048_metaverse.sql`）

> 所有表名与字段风格对齐本仓 Postgres 规范；未配 `DATABASE_URL` 时需提供内存 store 回落，保证无 DB 环境下可测。

1. **`metaverse_maps`**：地图主记录（`id`, `map_key` 唯一, `display_name`, `current_version`, `spawn_json`, `bounds_json`, `updated_at`）。
2. **`metaverse_map_versions`**：历史与当前版本清单（`id`, `map_id`, `version`, `manifest_json` TEXT 原样透传, `published_by`, `published_at`, 唯一索引 `(map_id, version)`）。
3. **`metaverse_rooms`**：公共房模板与个人房元数据（`id`, `room_key` 唯一, `room_type` `public|personal`, `map_id`, `owner_user_id` nullable, `title`, `visibility`, `password_hash`, `max_players` 默认 15, `status`, `created_at`, `updated_at`）。
4. **`metaverse_avatars`**：用户皮肤模型元数据（`id`, `user_id`, `sha256`, `object_key`, `size_bytes`, `triangle_count`, `status` `active|rejected`, `is_current`, `created_at`, 唯一索引 `(user_id, sha256)`）。
5. **（预留）`metaverse_room_props`**：未来个人房间家具摆放（`id`, `room_id`, `prop_id`, `model_id`, `transform_json`, `updated_at`）。

## 8. 契约设计

### 8.1 HTTP 端点

成功响应返回裸业务结构体，错误统一走 `apperr`（`{"code":"...","message":"..."}`）。

| 分组 | 方法与路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| 地图 | `GET /metaverse/maps/:mapKey/manifest` | 需会话 | 获取当前生效版本的 `manifest` 清单与 `mapVersion`（支持 `ETag` / `If-None-Match`） |
| 地图 | `GET /metaverse/maps/:mapKey/chunks/:chunkId` | 需会话 | 流式代理下载指定分块 `.glb`（支持 `?hash=` 校验与强缓存头） |
| 皮肤 | `POST /metaverse/avatars` | 需会话 | 上传个人 `.glb` 皮肤模型（multipart `file`），校验后设为可选或当前皮肤 |
| 皮肤 | `PUT /metaverse/avatars/current` | 需会话 | 切换当前皮肤（若在房内，触发 `avatar_changed` 广播） |
| 皮肤 | `GET /metaverse/avatars/me` | 需会话 | 查询自己已上传的皮肤列表 |
| 皮肤 | `GET /metaverse/avatars/:sha256/model` | 需会话 | 按内容哈希流式下载 `.glb` 模型（带强缓存头 `Cache-Control: immutable`） |
| 房间 | `GET /metaverse/rooms?type=public\|personal` | 需会话 | 查询当前可见房间列表（含在线人数、上限、`mapKey`） |
| 房间 | `POST /metaverse/rooms/personal` | 需会话 | 创建/获取本人个人房间 |
| 房间 | `PATCH /metaverse/rooms/:roomKey` | 需会话（房主） | 修改个人房间标题、可见性、密码 |
| 管理端 | `POST /admin/metaverse/maps/:mapKey/chunks` | 管理端 | 上传单个或批量分块 `.glb` |
| 管理端 | `POST /admin/metaverse/maps/:mapKey/publish` | 管理端 | 发布新 `mapVersion`（可选 `scope: all \| chunks`）并向在线房间推送 `map_update` |
| 管理端 | `POST /admin/metaverse/avatars/:id/reject` | 管理端 | 下架违规皮肤模型并通知相关用户回落默认模型 |

### 8.2 WebSocket 协议（`GET /metaverse/ws`）

握手携带 `Authorization: Bearer <token>`（与 `/chat/ws` 一致）。每连接默认 64 长度发送队列，满队列视作慢客户端主动断开；30s Ping / 10s 超时；单连接最长存活 30 分钟，到期以 `1001 reauth` 关闭供客户端刷新会话重连；**同用户仅允许 1 条活跃元宇宙连接**，新连接踢掉旧连接（`4001 replaced`）。

**客户端 → 服务端：**

```json
{"type":"ping"}
{"type":"join","roomKey":"plaza-1","password":""}
{"type":"leave"}
{"type":"move","seq":102,"state":"walking","pos":[1.2,0.0,3.4],"rotY":1.57,"actionId":""}
{"type":"emote","actionId":"wave"}
{"type":"chat","body":"大家好","clientMsgId":"m-1"}
{"type":"kick","targetUserId":42}
```

**服务端 → 客户端：**

```json
{"type":"pong"}
{"type":"room_snapshot","roomKey":"plaza-1","mapKey":"campus","mapVersion":12,"selfUserId":7,"entities":[...],"recentChats":[...]}
{"type":"user_joined","entity":{"userId":9,"state":"idle","pos":[0,0,0],"rotY":0,"avatarHash":"..."}}
{"type":"user_left","userId":9,"reason":"leave|timeout|kick"}
{"type":"state_batch","tick":418,"entities":[{"userId":7,"seq":102,"state":"walking","pos":[1.2,0.0,3.4],"rotY":1.57}]}
{"type":"avatar_changed","userId":7,"avatarHash":"..."}
{"type":"map_update","mapId":"campus","scope":"chunks","mapVersion":13,"changed":["c_0_1"],"removed":[]}
{"type":"chat","userId":7,"body":"大家好","clientMsgId":"m-1","sentAt":"..."}
{"type":"error","code":"room_full|forbidden|invalid_state|rate_limited","message":"..."}
```

## 9. 安全、限频与可观测性

- **限频**：`move` ≤ 20 msg/s、`chat` ≤ 1 msg/s（长度 ≤ 200 字符，经 `CheckText` 敏感词过滤）、`join` 防止高频进出刷屏。
- **反作弊基础校验**：单次位移距离与时间差推算速率上限（超速回拉）；坐标限制在 `map.bounds_json` 内。
- **资源安全**：皮肤 `.glb` 上传走后端中转校验魔数/大小/结构；下载走流式代理，不暴露 MinIO 凭据与内网地址。
- **可观测指标**：活跃房间数、全局在线人数、单房 Tick 耗时（告警阈值 > 20ms）、慢客户端踢出次数、异常位移/限频触发次数。

## 10. 分阶段实施计划与已知边界

### 10.1 实施顺序

1. **P0（最小闭环）**：`internal/metaverse/` 包骨架、`RoomManager`（懒加载 + 空房回收 + 并发原子控制）、`RoomActor`（状态机 + 10Hz `state_batch`）、`GET /metaverse/ws` 进退房与内存聊天气泡、单元测试与竞态测试（`go test -race`）。
2. **P1（地图与缓存链）**：`migrations/0048_metaverse.sql`（地图与房间表）、`ObjectStore` 接入、管理端上传/发布、`manifest` 与分块 `.glb` 代理下载、`map_update` 增量推送。
3. **P2（皮肤与个人房间）**：`.glb` 上传校验与哈希分发、个人房间 CRUD 与权限（好友/密码/踢人）、30s 断线宽限期、连接 `internal/app/metaverse_wiring.go` 装配。

### 10.2 已知边界

- 本期为**单实例内存运行态**设计（支撑 100 人在线绰绰有余）。若未来横向扩多副本，必须引入 `roomKey -> instanceId` 归属路由（Redis + 网关粘性路由）。
- 房间内聊天为临时内存缓冲（最近 20–50 条），**不保证跨重启持久化**。
- 原生 Android `Authorization` 头握手；如后续开放 Web 端，需另行设计一次性 WS ticket。
