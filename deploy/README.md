# 部署说明（生产）

后端是独立 Git 仓库（嵌套在 monorepo 的 `apps/` 下，由自身仓库管理）。
**CI/CD 分工**：

| 平台 | 文件 | 职责 |
| --- | --- | --- |
| GitHub Actions | `.github/workflows/ci.yml` | `make check`（静态检查 + 格式 + 全部测试）验证编译/错误；通过后在 main 上推送 `deploy-*` 标签触发 Gitee Go |
| Gitee Go | `.workflow/deploy.yml` | 服务器侧（shell@agent）编译二进制 + 服务器本地重建镜像 + 探活回滚 |
| GitHub Actions（客户端仓库） | `nongyu-app-plus/.github/workflows/ci.yml`、`release.yml` | `ci.yml` 跑单测 + Release 构建；`release.yml` 在 `v*` 标签时构建 APK、建 GitHub Release、推 `release-assets` 并触发服务端发布 |
| Gitee Go（本仓库） | `.workflow/app-release.yml` | 服务器侧把 `release-assets` 的 APK 登记进应用发布域，并用 hdiffz 生成增量补丁 |

客户端发版链（详见文末「客户端自动发布」）：

```
客户端 push tag v<versionName>
  ├─ GitHub Actions ci.yml：master/PR 单测 + assembleUserRelease 验证
  ├─ GitHub Actions release.yml：构建 APK → GitHub Release
  ├─ release-assets（APK + release.json）先推 GitHub，再把同一 commit 直推 Gitee 客户端仓库
  └─ 推 deploy-app-<versionName>-<run> 标签到本仓库 Gitee
        └─ Gitee Go .workflow/app-release.yml（主机组 nongyu-prod 服务器执行）
              └─ 拉 release-assets → POST /admin/releases 登记整包
                    → hdiffz 对最近 K=10 个旧版本生成补丁（hpatchz 回放校验）
                    → POST /admin/releases/{to}/patches 上传补丁
```

GitHub 的 `main` push 会同步一份到 Gitee；但 Gitee 的镜像同步**不会产生 Gitee Go 的 push 事件**，
所以 GitHub Actions 在 `make check` 通过后，会等 Gitee 镜像同步到本次提交，再推送一个
`deploy-<sha>-<run>` 标签到 Gitee，用真实 push 事件触发 Gitee Go 流水线。

## 架构

```
本地 push GitHub main
  ├─ GitHub Actions ci.yml：make check（编译/格式/测试验证）
  │     └─ 通过后：等待 Gitee main 同步到本次提交 → 推送 deploy-<sha>-<run> 标签到 Gitee
  └─ GitHub → Gitee 镜像同步（自动）
        └─ Gitee Go .workflow/deploy.yml（实际由 GitHub Action 推送的 deploy-* 标签触发；镜像同步本身不产生 push 事件）
              └─ shell@agent（主机组 nongyu-prod = 生产服务器）
                   安装/使用服务器上的 Go 1.26（/usr/local/go）
                   git clone Gitee main 源码到 /opt/nongyu/src
                   go build 出 Linux 静态二进制（编译门禁）
                   执行 deploy/gitee-deploy.sh：
                     服务器本地 docker build 新镜像 nongyu-backend:<commit>
                     记录当前容器镜像 ID 作为回滚点
                     tag 新镜像为 latest → compose 只重建 server
                     轮询 http://127.0.0.1:3000/healthz，失败自动回滚
```

> 标签触发产生的构建在 Gitee Go 构建历史里按标签 ref 展示（不是 main 分支视图），
> 流水线脚本始终 `git clone main`，所以部署的是 main 上的同一提交。
> 两条服务器流水线（`.workflow/deploy.yml` 与 `.workflow/app-release.yml`）
> 在脚本开头都用 `flock -x /var/lock/nongyu-server-job.lock` 串行化——
> Gitee Go 的 `blocking: true` 只保证单条流水线内串行，跨流水线并发会同时操作
> `/opt/nongyu/src` 导致 `git clone` exit 128。
> GitHub Actions 需要仓库 Secrets：`GITEE_USER`（Gitee 用户名 `drayee`）和
> `GITEE_PASS`（Gitee 登录密码/推送凭据；不要写进仓库或日志）。

依赖（postgres18/redis7/minio）在服务器初始化时一次性备好，日常部署不碰。

**为什么部署不放 GitHub Actions**：实测（2026-11-19）GitHub runner 出口 IP（境外）
到服务器 `103.236.88.53` 的所有端口全超时；服务器安全组全开放、runner 到
`1.1.1.1`/`github.com` 正常，是境外到该 IP 的国际路由不通，非配置问题。
Gitee Go 的主机 agent 在境内服务器上执行，不存在这条路由问题。

**为什么在服务器上构建，而不是 Gitee 云端构建 / 推私有 registry**：
- 实测 Gitee Go 的 `build@gcc` 云端构建任务在当前账号上会长时间卡在「代码克隆」之后不进入
  任务执行（2026-12-18 手动两次均如此），而自带 `build@golang` 只支持到 Go 1.24，
  项目需要 Go 1.26；
- 私有 registry 是 HTTP + basic auth，`build@docker` 推送 HTTP registry 需要额外 insecure 配置；
- 服务器已安装 Go 1.26.0（`/usr/local/go`）且本来就有运行镜像所需的 distroless 文件系统，
  服务器本地 `docker build` 不需要联网拉任何镜像，链路最短、最可控；
- 代价是构建会占用生产服务器 CPU/内存，因此单条流水线内用 `blocking: true` 串行，
  跨流水线（部署/客户端发布）再用服务器级 `flock` 互斥。

> 当前 Gitee 仓库是公开仓库，所以流水线里 `git clone` 不需要凭据；如果以后改为私有仓库，
> 需要在 Gitee Go 里配置凭据或改用部署公钥，不能再用匿名 clone。

旧的「本地构建 → 私有 registry → 服务器拉取」流程（`deploy/push.sh` + `deploy/deploy.sh`）
**保留为应急兜底**，见文末「备用：本地推送」。

## 一次性配置（已完成，仅备查）

以下步骤在 Gitee 网页和服务器上各做一次，之后日常部署只需 push GitHub `main`。
2026-12-18 已全部完成并跑通端到端自动部署（GitHub Actions CI → 推 deploy 标签 →
Gitee Go 自动构建 → 服务器更新镜像健康）。

### 1. Gitee 仓库与 Gitee Go

1. 确认 GitHub → Gitee 同步已把本仓库（含 `.workflow/deploy.yml`）同步到 Gitee，
   且 Gitee 仓库默认分支是 `main`（流水线触发器写的是 `precise: main`；
   如果 Gitee 分支是 `master`，把 `.workflow/deploy.yml` 里的 `main` 改掉）。
2. 打开 Gitee 仓库 → 「流水线 / Gitee Go」→ 按提示开通 Gitee Go
   （需要账号绑定手机号）。免费额度：单仓库 200 分钟永久 + 个人每月 500 分钟。
3. 在 Gitee Go 中确认流水线 `deploy-prod` 已出现。如果只同步了 `.workflow/deploy.yml`
   但流水线列表里没有（Gitee Go 偶发不自动注册），点「新建流水线」→ 代码视图/导入，
   使用仓库里的 `.workflow/deploy.yml` 保存即可。

### 2. Gitee Go 主机组（生产服务器）

1. 在 Gitee Go 的「主机管理 / 主机组」中新建主机组：
   - 主机组标识别（hostGroupID）：`nongyu-prod`
   - 类型：公网主机 / 自主导入（按页面提供的选项）
   - 关联到本仓库（如果页面要求选择仓库作用域）
2. 添加主机 `103.236.88.53`，按页面给出的命令**在服务器上以 root 执行**安装 agent
   （agent 会以后台进程运行；服务器需要能出网访问 `server-agent.gitee.com`）。
3. 在服务器上确认 agent 进程在跑，并且 agent 运行用户能执行 `docker ps`、
   `docker compose version`（以 root 安装时天然满足）。

> 主机组标识必须与 `.workflow/deploy.yml` 里的 `hostGroupID.ID: nongyu-prod` 一致；
> `hostGroupID` 是对象结构（`ID` + `hostID` 列表，hostID 为主机 agent 的 uuid），
> 不是裸字符串。想改主机组名就同时改 `ID` 并更新 `hostID`。

### 3. 服务器前置检查（已完成，仅备查）

当前服务器已经完成：
- 安装 Go 1.26.0 到 `/usr/local/go`（流水线脚本里也有缺失时自动安装的兜底）；
- 安装 HDiffPatch 命令行工具到 `/usr/local/bin/hdiffz`、`/usr/local/bin/hpatchz`
  （v5.1.3；服务器无法访问 GitHub，二进制由本地下载后 scp 上传）；
- 客户端自动发布用的 Gitee Go 流水线在本仓库的 `.workflow/app-release.yml`；
  客户端仓库只走 GitHub Actions，不依赖客户端仓库开通 Gitee Go；
- `/opt/nongyu/apk-cache/` 缓存最近版本 APK（供服务端 hdiffz 生成补丁；缺失时脚本会从
  MinIO 回填）；`/opt/nongyu/client-release-assets/` 为每次拉取的 `release-assets` 临时目录；
- 本地重建了基镜像 `gcr.io/distroless/static-debian12:nonroot`（733kB，从当前运行镜像的
  rootfs 去掉 `/app/server` 后 `docker import` 而来，见下方命令）；
- Gitee Go agent 已安装到 `/opt/gitee-go-runner`，并用 systemd 常驻：
  `/etc/systemd/system/gitee-go-runner.service`（`Environment=HOME=/root` 必须设置，
  否则 agent 会 panic: `$HOME is not defined`）；
- 主机组 `nongyu-prod`（名称「农屿生产服务器」，授权仓库 `drayee/nongyu-backend-plus`）
  已创建，服务器主机在线；
- GitHub 仓库 Secrets 已设置 `GITEE_USER` / `GITEE_PASS`，用于 GitHub Actions 向 Gitee
  推送 `deploy-<sha>-<run>` 标签（注意：当前用的是 Gitee 登录凭据，后续若能创建
  Gitee 私人令牌，建议换成 PAT 并只保留必要的 `projects` 权限）。

重建基镜像的命令（仅当 `gcr.io/distroless/static-debian12:nonroot` 在服务器上丢失时需要）：

```bash
docker create --name tmp-base nongyu-backend:latest
docker export tmp-base -o /tmp/nongyu-base-rootfs.tar
docker rm tmp-base
tar --delete -f /tmp/nongyu-base-rootfs.tar app/server
docker import \
  --change 'WORKDIR /app' \
  --change 'USER nonroot:nonroot' \
  --change 'EXPOSE 8080' \
  --change 'ENTRYPOINT ["/app/server"]' \
  /tmp/nongyu-base-rootfs.tar gcr.io/distroless/static-debian12:nonroot
rm -f /tmp/nongyu-base-rootfs.tar
```

在服务器上确认：

```bash
# 1) docker 与 compose v2
docker version
docker compose version

# 2) 运行镜像的基镜像已在本地（构建时不联网拉取）
docker image inspect gcr.io/distroless/static-debian12:nonroot >/dev/null && echo base-ok

# 3) 生产配置与 compose 文件
ls -l /opt/nongyu/.env /opt/nongyu/docker-compose.prod.yml

# 4) 当前服务健康（宿主机映射端口 3000，不是容器内 8080）
curl -fsS http://127.0.0.1:3000/healthz

# 5) Go 工具链与 Gitee Go agent
/usr/local/go/bin/go version
systemctl is-active gitee-go-runner.service
```

### 4. 首次验证

1. 手动在 Gitee Go 点一次「执行流水线」，确认流水线成功（当前只有一个 `deploy` stage / `shell@agent` 步骤），
   服务器 `/healthz` 返回 200。
2. 再向 GitHub `main` 推一个测试提交，确认：
   - GitHub Actions CI 正常跑；
   - Gitee 仓库收到同步提交；
   - Gitee Go 自动触发新构建并部署成功。
3. 如果 Gitee Go **没有自动触发**：
   - 检查 Gitee 仓库是否是「只读镜像」且镜像同步不产生 push 事件；
   - 可改用 GitHub Action 直接 `git push` 到 Gitee（真实 push 会触发 Gitee Go），
     或先在 Gitee Go 页面手动执行；
   - 也可以给流水线加定时触发，但会增加构建分钟消耗，默认不加。

## 日常部署

```bash
git push origin main
```

- GitHub Actions 跑 `make check` 做编译/错误验证；
- 通过后 GitHub Actions 等待 Gitee 镜像同步，再推 `deploy-<sha>-<run>` 标签；
- Gitee Go 在服务器侧只做 `go build`（**不再在 Gitee 云端跑 gofmt/vet/test**），然后本地构建镜像、重建 `server` 容器并探活，失败自动回滚；
- `server` 启动时会自动执行 `migrations/*.sql`（按文件名升序重放，全部 `IF NOT EXISTS` 幂等）；部署即会落迁移，GitHub Actions CI 不连接生产数据库。

> 客户端版本同步见文末「客户端自动发布」：推送客户端 `v<versionName>` 标签即自动登记整包并生成增量补丁；
> 只有客户端仓库还没加 workflow 或流水线失败时才需要按旧流程手工补录。

### 回滚与排查

- 探活失败时 `gitee-deploy.sh` 自动把 `nongyu-backend:latest` 指回上一镜像 ID 并重建 server。
- 手动查看：Gitee Go 流水线的阶段日志；服务器上：
  ```bash
  cd /opt/nongyu
  docker compose -f docker-compose.prod.yml ps
  docker logs --tail 100 nongyu-server
  curl -fsS http://127.0.0.1:3000/healthz
  docker images nongyu-backend
  ```
- 手动回滚到某个镜像 ID：
  ```bash
  docker tag <旧镜像ID> nongyu-backend:latest
  docker compose -f /opt/nongyu/docker-compose.prod.yml up -d --no-deps --force-recreate server
  ```
- 源码克隆/构建目录在服务器 `/opt/nongyu/src`（由流水线每次 `git clone --depth 1 --branch main` 覆盖）；
  客户端发布临时目录是 `/opt/nongyu/client-release-assets`，APK 缓存是 `/opt/nongyu/apk-cache`。
- 旧镜像会累积，定期清理不再需要的 `nongyu-backend:<旧sha>`（至少保留当前和上一个回滚点）。

## 服务器现状（103.236.88.53）

- `/opt/nongyu/`：`.env`（600）、`docker-compose.prod.yml`、`src/`（流水线源码克隆）、`apk-cache/`（客户端旧版 APK 缓存）、`client-release-assets/`（客户端发布临时目录）
- `/var/lib/nongyu/{postgres,redis,minio,registry}`：持久化数据
- 私有 registry：`nongyu-registry` 容器，监听 `5000`，basic auth（bcrypt）（备用流程保留）
- 四个容器 `nongyu-{postgres,redis,minio,server}` 均 healthy，`/healthz` 正常
- `/usr/local/bin/{hdiffz,hpatchz}`（客户端增量补丁）；Gitee Go agent 由 systemd 常驻

## 服务器初始化（已完成，仅备查）

1. 依赖镜像离线导入：`postgres:18-alpine`、`redis:7-alpine`、`minio/minio:latest`
   （服务器任何镜像源都拉不到 blob，必须 `docker save` 传 tar 再 `docker load`）。
2. 私有 registry 镜像 `registry:2` 同样离线导入。
3. 起 registry（密码只走环境变量）：
   ```bash
   REG_USER=nongyu REG_PASS='<强密码>' bash deploy/setup-registry.sh
   ```
4. 应用容器：`docker compose -f docker-compose.prod.yml up -d --no-deps server`。

注意 Postgres 18 数据挂到 `/var/lib/postgresql`（不是 `.../data`）。
`.env` 里除应用配置外还要有 `DB_PASS`/`REDIS_PASS`/`MINIO_PASS` 供 compose 展开。
MinIO 桶 `nongyu` 需手动建一次（服务不自动建桶）：
```bash
docker exec -e MC_HOST_local="http://nongyu:<pass>@nongyu-minio:9000" nongyu-minio \
  mc mb --ignore-existing local/nongyu
```

## 对外地址（NAT，已配置）

| 服务 | 外部地址 | 服务器内部 |
| --- | --- | --- |
| 应用 API | `http://103.236.88.53:57979` | `127.0.0.1:3000`（compose `3000:8080`，容器监听 8080） |
| 私有 registry | `103.236.88.53:61971` | `127.0.0.1:5000` |

验证：`http://103.236.88.53:57979/healthz` → 200 `{"status":"ok"}`；
`/status` → 401（prod 鉴权生效）。registry 未认证 401、认证 200。

**注意**：服务器从 registry 拉镜像必须用 `localhost:5000`，不要走公网 `61971`
（服务器连自己的公网 IP 绕 NAT 不通）。

## 备用：本地推送（私有 registry 流程）

仅当 Gitee Go 不可用 / 需要紧急部署时使用：

1. Docker Desktop → Settings → Docker Engine，把 registry 加入 insecure：
   ```json
   "insecure-registries": ["103.236.88.53:61971"]
   ```
   （配置文件实际在 `~/.docker/daemon.json`，改后需重启 Docker Desktop。）
2. 一条命令（凭据不落盘）：
   ```bash
   REGISTRY=103.236.88.53:61971 \
   REG_USER=nongyu REG_PASS='<密码>' \
   SSH_HOST=103.236.88.53 SSH_PORT=44400 SSH_USER=root \
   bash deploy/push.sh
   ```
   脚本会：编译 → 打包 → push（`tag` + `latest`）→ SSH 到服务器 pull + 重建 +
   探活；失败自动回滚到上一镜像。

`deploy/deploy.sh` 是配合旧 GitHub Actions SSH 流程的镜像 tar 部署脚本，现已不参与主流程，
保留作兜底。

## 安全

- 凭据只在环境变量、服务器 `.env`/htpasswd、Gitee Go 主机组凭据；仓库、日志、审计不含明文。
- Gitee Go 主机组由 Gitee 托管的 agent 凭据连接，流水线 YAML 里不写 SSH 私钥或密码。
- registry 强制 basic auth，未认证 401（备用流程）。
- `APP_ENV=prod` 强校验：`AUTH_KEY`/`TICKET_KEY` 非占位 ≥32 字节、`REDIS_ADDR` 必填、
  `APP_SIGNING_KEYS` 必填、`HTTP_ENFORCE` 不得关。
- 当前 `APP_SIGNING_KEYS` 是开发内置值，正式发版前必须换生产密钥并做 kid 轮换。

## 客户端自动发布（2026-12-18 起）

**客户端 `v<versionName>` 标签推送后自动发布，不再需要每次部署后手工补录。**
链路（客户端仓库 `NongyuSystem/nongyu-app-plus`）：

1. `.github/workflows/ci.yml`：push `master` / PR 跑 `testUserDebugUnitTest` + `assembleUserRelease`；
2. `.github/workflows/release.yml`：push tag `v*` 或手动 `workflow_dispatch` 触发；
   - 校验 tag 与 `app/build.gradle.kts` 的 `versionName` 一致；
   - 构建 `app-user-release.apk`（单测由 `ci.yml` 在 master 负责）；
   - 创建/更新 GitHub Release 并上传 `app-user-release.apk`；
   - 把 APK + `release.json` 推送到**客户端 GitHub 仓库的 `release-assets` 分支**，
     再把同一 commit 的 `release-assets` 直接推到 Gitee 客户端仓库（避免非默认分支镜像同步滞后），
     然后推 `deploy-app-<versionName>-<run>` 标签到本仓库 Gitee；
3. 本仓库 `.workflow/app-release.yml`（Gitee Go，主机组 `nongyu-prod` = 生产服务器）：
   - 拉 `release-assets`，校验 `sha256` / `size`；
   - 用服务器 `.env` 的 `AUTH_KEY` 临时签发 admin 会话（写入 `sessions`，用完即删）；
   - `POST /admin/releases` 登记整包；
   - 对最近 K=10 个旧版本（按 `versionCode` 降序）用 `/usr/local/bin/hdiffz` 生成补丁，
     体积 ≥65% 整包的跳过；用 `/usr/local/bin/hpatchz` 回放校验后
     `POST /admin/releases/{to}/patches` 上传；
   - 缓存 APK 到 `/opt/nongyu/apk-cache/`，旧缓存缺失时从 MinIO 回填。

客户端仓库需要在 GitHub 配置的 Secrets：

| Secret | 用途 |
| --- | --- |
| `GITEE_USER` / `GITEE_PASS` | 推 `release-assets` 分支、推 `deploy-app-*` 标签到 Gitee |
| `GOOGLE_SERVICES_JSON_B64` | Firebase `app/google-services.json`（不入库）的 base64 |
| `RELEASE_KEYSTORE_B64` / `RELEASE_KEYSTORE_PASSWORD` / `RELEASE_KEY_ALIAS` / `RELEASE_KEY_PASSWORD` | 固定发布签名 keystore（release.yml 构建时解码并签名；缺失会直接失败） |

> **签名必须固定**：Android 更新安装要求新包与已安装包证书指纹一致。此前 `release` 直接用
> `signingConfigs.getByName("debug")`，GitHub runner 每次生成的 debug keystore 都不同，
> 导致 0.0.85 的 GitHub Actions 构建证书（`391BAFEA...`）与 0.0.83/更早版本
> （`5A7EA1FF...`）不同，安装时提示「签名不一致」。现已改为 CI 从 Secrets 注入固定 keystore，
> 当前沿用证书 `SHA256=5A7EA1FF88548BECBA5AAF42EDC73D5A4E44E8613D4377EE3599DD8B385AD96B`
> 与 0.0.83 及更早版本一致；0.0.85 已用该证书重签替换。

注意：

- 客户端 Gitee 仓库需保持公开（服务端脚本从 `raw/master/deploy/gitee_release.py` 拉脚本、
  拉 `release-assets` 分支）；如果改私有，需要给流水线配凭据；
- **`release-assets` 的同步策略**：先推 GitHub，再把同一 commit 直接推到 Gitee；
  Gitee 的 GitHub 镜像同步以 GitHub 为准，会删掉 Gitee 侧多出来的分支（实测直接推的
  独有分支会被下一次同步清掉）。两边指向同一 commit 时不会被误删，也避免只依赖镜像同步
  导致发布卡在等待分支同步（0.0.86test 实测非默认分支镜像同步未及时更新，workflow 超时失败）；
- `release-assets` 分支每次 force-push 覆盖，只保留最新发布物；
- 同一 `versionCode` 已登记时整包上传返回 409 会跳过，补丁也按 409 幂等跳过，可安全重跑；
- 增量补丁是**直达最新版**：客户端传 `currentVersionCode`，服务端回最近 K 个版本的补丁信息，
  客户端先下补丁用 `libhpatchz.so` 合成并校验整包 sha256，失败自动降级全量包；
- 服务端发布脚本会通过 `docker exec nongyu-postgres psql` 执行少量 DML（临时 admin 会话、查发布/补丁表），用完删除会话；不执行建表迁移。

### 旧手工补录流程（仅兜底）

**若客户端 release workflow 未跑或失败**，仍可手工把 GitHub Release 上的
`app-user-release.apk`（tag `v<versionName>`）登记到服务器「应用发布」域
（`app_releases` 表 + MinIO 包体）：

**比对**（服务器现有版本）：

```bash
# 在服务器上查 app_releases（或走 /releases/android/latest?applicationId=com.nongyu.appplus）
docker exec nongyu-postgres psql -U <dbuser> -d nongyu \
  -c "SELECT version_code, version_name FROM app_releases WHERE app_id='com.nongyu.appplus' ORDER BY version_code;"
```

**客户端所有版本**：

```bash
gh release list -R NongyuSystem/nongyu-app-plus --limit 100
gh api repos/NongyuSystem/nongyu-app-plus/releases?per_page=100
```

**每个缺失版本的上传**（`POST /admin/releases`，multipart）：

```bash
curl -sS -X POST "http://103.236.88.53:57979/admin/releases" \
  -H "Authorization: Bearer <admin 会话令牌>" \
  -F "applicationId=com.nongyu.appplus" \
  -F "versionCode=<该 tag 的 versionCode>" \
  -F "versionName=<versionName，如 0.0.79test>" \
  -F "changelog=<Release 标题或说明>" \
  -F "file=@app-user-release.apk"
```

注意：

- `versionCode` / `versionName` 从该 Release 的 tag 里的
  `app/build.gradle.kts` 读（`versionCode = N` / `versionName = "X"`），不要靠猜；
- **按 `versionCode` 升序**上传，`latest` 取 versionCode 最大者，顺序错了 latest 语义会错；
- 版本不可变：同一 `(applicationId, versionCode)` 重复上传返回 `409`，可视为已存在跳过；
- admin 令牌：用管理员账号走 `POST /identity/login/admin`，或由已有 admin 会话签发。
  **令牌不要写进仓库或脚本**。

当前客户端新版本已由 `v<versionName>` 标签自动登记；历史版本以 `gh release list -R NongyuSystem/nongyu-app-plus`
与服务器 `app_releases` 实际记录比对为准，不再维护手工版本清单。
