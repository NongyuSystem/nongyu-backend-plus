# nongyu-backend-plus

新农屿后端的 Go 服务。**独立于旧农屿（`nongyu-system` monorepo）的全新仓库**，不复用旧后端代码、表结构与部署链路。本仓承载**多个业务 effort**（WebVPN 能力重写、身份域/平台底座、六类常见功能），每个 effort 各自有 PRD / Spec，见 [`docs/specs/`](docs/specs/)。

## 状态

已承载身份、内容、消息、埋点、皮肤、教务、二课、校内状态、运维等多个业务域，
各域自带 handler / service / 仓储接口；`migrations/` 下的 SQL 是建表形状的**唯一权威源**。
`GET /healthz` 只报进程存活，依赖状态看 `GET /status`。

### 业务域一览

| 域 | 路径 | 承载内容 |
| --- | --- | --- |
| 身份 | `internal/identity/` | 登录（学校认证/密码）、会话、账号自助（设备/邮箱/密码/冻结/注销）、用户管理端 |
| 内容 | `internal/content/` | 公告、帖子（含附件） |
| 消息 | `internal/message/` | 站内信、通知、未读数 |
| 埋点 | `internal/extras/track/` | 用户行为事件 |
| 皮肤 | `internal/skin/` | 皮肤包上传、激活、下载 |
| 教务 | `internal/school/jiaowu/` | 课程表、成绩七范围、考试、排名、评教等（按 `dataType`） |
| 二课 | `internal/school/secondclass/` | 配方下发（50 条）、缓存回传、i川农 token 托管 |
| 校内网站 | `internal/school/sites/` | 校内站点清单 + 服务端 cookie 链路 |
| 任务/学工 | `internal/school/tasks/`、`xsgz/` | 课程任务、学工档案同步 |
| 门禁/考勤 | `internal/school/presence/`、`cas/`、`schoolauth/` | 校内状态、CAS、学校认证适配 |
| 扩展 | `internal/extras/` | 关于页、高德密钥池、教室底图、安装包发布、**发布产物下载**、天气 |
| 运维 | `internal/ops/` | 审计查询、配置查看、运行时配置热改、**容器运维**（状态/日志/重启） |

## 技术选型

| 项 | 值 |
| --- | --- |
| 语言 | Go 1.26 |
| HTTP 框架 | Gin |
| 架构 | **模块化单体**（一个仓库 / 一个 module / 一个进程，内部按业务域分包 + 域内 `store/` 分层） |
| 配置 | 环境变量（见 `.env.example`） |
| 存储 | 按 `DATABASE_URL` / `REDIS_ADDR` 等配置切换：配了走 Postgres / Redis 实现，未配退化为进程内存（**显式告警**，不静默降级）；切换点集中在 `internal/app/repos.go` |

## 目录结构

```
nongyu-backend-plus/
├── cmd/server/            # 唯一入口：装配 + 启动 + 优雅关停
├── internal/
│   ├── app/               # 装配层（composition root）：依赖注入只在这里
│   │   ├── notify/        # 跨域编排单元（通知派生）
│   │   ├── bridge/        # 跨域适配器：把 A 域接口接成 B 域要求的形状
│   │   └── httpserver/    # HTTP 外壳：超时配置、/status 观测、请求签名接线
│   ├── config/            # 环境变量读取与校验（见 .env.example，48 变量）
│   ├── server/            # Gin 适配层：路由、中间件、/healthz、/status、请求签名
│   ├── apperr/            # 统一业务错误码与 HTTP 映射（apperr.Errorf / WriteGin）
│   ├── pagination/        # 游标分页（afterId 风格）公共实现
│   ├── architecture/      # import 方向守卫测试（防止分层再次倒置）
│   ├── platform/          # 最底层通用能力，零业务域依赖
│   │   ├── model/         # 零依赖叶子包：共享值类型（User/Session/TicketRef）+ 哨兵错误
│   │   ├── pg/            # Postgres：迁移、测试 schema、身份仓储、DDL 工具、学工档案落库
│   │   ├── redis/         # Redis：票据存储、会话热副本、连接选项
│   │   ├── cache/         # 通用缓存：穿透/雪崩/击穿/降级 + 熔断 + 幂等锁
│   │   ├── mail/          # 邮件投递、验证码存储、审计落库与查询
│   │   ├── objectstore/   # 对象存储（MinIO）实现
│   │   └── （根）         # 契约接口、类型别名转发、AES/时钟/HTTPDoer/Mock 替身
│   ├── identity/          # 身份域（含 flow 编排、login 子域、user 子域 + store/）
│   ├── content/           # 内容域：post / announcement（各带 store/）
│   ├── message/           # 消息域（含 store/）
│   ├── skin/              # 皮肤包域（含 store/）
│   ├── ops/               # 运维域：审计、配置、运行时配置（rtconfig/）、容器运维（dockerops/）
│   ├── extras/            # 扩展域：about / apikey / classroom / publish / release / track / weather
│   └── school/            # 校内能力：jiaowu / secondclass / sites / tasks / xsgz / presence / cas / schoolauth
├── migrations/            # schema 变更（单向有序；启动时幂等执行）
│   └── migrations.go      # //go:embed *.sql，权威 DDL 的唯一来源
├── deploy/                # 部署示例（Dockerfile / systemd / compose）
├── tools/                 # 端到端验证脚本（//go:build ignore，go run 手动执行）
├── docs/
│   ├── specs/             # 规格文档（SDD：PRD → Spec → 编码）
│   ├── tech/              # 技术方案、契约与决策记录
│   └── plans/             # 实施计划（需要时）
├── go.mod / go.sum
├── Makefile / scripts/dev-start.{sh,ps1,bat}   # 常用命令；本机启动脚本（读 .env + 探测）
├── .env.example           # 配置模板（48 变量全量，真实值不入库）
└── README.md
```

> 目录分层判据（2026-11 结构整改后）：
> - **域根**：实体 + 仓储接口 + 业务规则，不含 SQL、不含 `gin`；
> - **`<域>/store/`**：该域的 Postgres / 内存实现，可 import 域根，域根不能反向 import 它；
> - **`app/`**：只做「构造具体实现 → 注入接口」的接线，不写业务判断。

## 架构约束（长期不可破）

1. **业务域之间不互相 import**，协作统一走 `internal/app` 装配层编排。
2. **业务域只依赖 `internal/platform` 定义的接口**，不直接 import 数据库驱动、S3 SDK 等具体实现。
3. **进程无状态**：状态全部外置（DB / 缓存 / 对象存储），以便水平扩副本。
4. `internal/<业务域>` 内部自带 handler / service / repo 接口；**存储实现放该域的 `store/` 子包**，
   不得放在 `internal/platform` 下——platform 是最底层，不能反向依赖业务域。
   （历史上曾放 `platform/pgstore`，已按域拆走；`internal/architecture/` 有守卫测试锁住这条。）
5. 不提前建 `pkg/utils`、`common` 这类垃圾场包；确有跨项目复用需求时再开 `pkg/`。

## 本地运行

```bash
# 依赖
go mod tidy

# 启动
#   端口由 .env 的 ADDR 决定；未配置时默认 :8080
#   本仓库开发环境的 .env 里是 ADDR=:3000
make run
# 或
go run ./cmd/server
```

**推荐用脚本启动**（读 `.env` → 起进程 → 探测端点，Windows/macOS/Linux 都有）：

```bash
scripts/dev-start.sh      # macOS / Linux
scripts/dev-start.ps1     # Windows PowerShell
scripts/dev-start.bat     # Windows cmd
```

脚本会打印装配摘要与端点探测结果，并明确提示
**401 只代表「需要登录」，不代表端点已实现**——要确认端点真的注册了，
看启动日志里的 `GIN-debug` 路由表。

```bash
# 验证（端口以 ADDR 为准，下例是 :3000）
curl http://127.0.0.1:3000/healthz
# 期望：{"status":"ok"}
```

> `GET /healthz` 不校验依赖，也不要求会话；其余端点都要求请求签名
> （`X-Nongyu-Key-Id` / `Timestamp` / `Nonce` / `Signature`，见 `docs/adr/0003-安卓请求签名.md`），
> 业务端点还需 `Authorization: Bearer <会话>`。

## 常用命令

```bash
make build      # 编译到 bin/server
make test       # 单元测试
make vet        # 静态检查
make fmt        # gofmt 并写回
make check      # CI 跑的就是这条 = vet + fmt-check + test
make tidy       # 整理依赖
make clean      # 清理产物
```

> ⚠️ `make fmt-check` 是 **`gofmt -l .`（全仓库）**。提交前请用它自查，
> 只检查 `internal/` 会漏掉 `tools/` 下的脚本——CI 会因此变红。

## 开发流程（SDD）

本仓库遵循规格驱动开发：**PRD → Spec → 技术方案（按需）→ 实施计划 → 编码 → 人工 Review**。
新增业务接口前须先补 PRD 与 `docs/specs/` 下的规格，禁止无规格直接写业务代码。`docs/specs/` 下按 effort 分文件；本仓当前并行承载多个 effort，各自有 PRD。

结构调整（重构、拆包、改分层）不需要新规格，但**必须**：改动同一次提交里同步注释与 README 目录说明，
且 `internal/architecture/` 的三条 import 方向守卫必须保持绿。

## 部署

**CI 不负责部署**：GitHub runner（境外）到生产服务器（境内）国际路由不通，
实测全端口超时。所以生产部署走「本地构建 → 私有 registry → 服务器拉取」，
流程见 [`deploy/README.md`](deploy/README.md)。

- CI（`.github/workflows/ci.yml`）只做 `make check`：静态检查 + 格式 + 全部测试。
- 数据容器（Postgres / Redis / MinIO）在服务器上是 **bind mount** 到 `/var/lib/nongyu/*`，
  容器重建不丢数据；本地开发用的可能是匿名卷，两者不一样，别拿本地行为推断线上。
- 迁移在启动时幂等执行（`migrations/`），新增 SQL 必须按序号追加、不可改历史文件。

## 与旧农屿的关系

新农屿基本不复用以前的后端实现。`apps/nongyu-go-track-server` 是旧农屿已下线的 Go 埋点服务，仅作历史对照，**不是本仓库的现行源码或依赖来源**。
