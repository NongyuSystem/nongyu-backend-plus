#!/usr/bin/env bash
# Gitee Go 流水线在服务器上的部署脚本（由 .workflow/deploy.yml 的 shell@agent 调用）。
#
# 用法：
#   bash gitee-deploy.sh <源码目录> [commit sha] [compose 目录，默认 /opt/nongyu]
#
# 说明：
#   - 源码目录由 .workflow/deploy.yml 克隆到 /opt/nongyu/src，里面已有 bin/server 与 Dockerfile.bin；
#   - commit sha 缺省时先读源码目录的 git HEAD（没有 git 再尝试 commit.txt，最后用 manual-时间戳）；
#   - 服务器本地构建新镜像，不依赖私有 registry，也不从外部拉基础镜像；
#   - 先记录当前运行容器的镜像 ID 作为回滚点，探活失败自动回滚。
#
# 前置：
#   - 服务器已安装 docker + docker compose v2；
#   - 本地已有基镜像 gcr.io/distroless/static-debian12:nonroot
#     （当前线上 nongyu-backend 镜像即基于它，通常已在本地）；
#   - /opt/nongyu/.env 存在（生产配置，不入库）；
#   - /opt/nongyu/docker-compose.prod.yml 存在（源码目录里带了同名文件时会自动更新并备份旧文件）。
#
# 幂等：可重复执行；首次部署（没有旧容器）失败时直接报错退出。
set -Eeuo pipefail

SRC_DIR="${1:?需要源码目录}"
SHA="${2:-}"
COMPOSE_DIR="${3:-/opt/nongyu}"

export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:${PATH:-}"

# 源码目录里找编译产物与 Dockerfile；保持 find 以兼容旧的制品嵌套目录。
SERVER_BIN="$(find "$SRC_DIR" -type f -name server | head -n 1 || true)"
DOCKERFILE="$(find "$SRC_DIR" -type f -name Dockerfile.bin | head -n 1 || true)"
if [ -z "$SERVER_BIN" ] || [ -z "$DOCKERFILE" ]; then
  echo "[deploy] 源码目录里找不到 server 或 Dockerfile.bin：$SRC_DIR" >&2
  find "$SRC_DIR" -maxdepth 4 -type f | sort >&2 || true
  exit 1
fi

if [ -z "$SHA" ]; then
  if [ -d "$SRC_DIR/.git" ]; then
    SHA="$(git -C "$SRC_DIR" rev-parse --short=12 HEAD 2>/dev/null || true)"
  fi
  if [ -z "$SHA" ]; then
    COMMIT_FILE="$(find "$SRC_DIR" -type f -name commit.txt | head -n 1 || true)"
    if [ -n "$COMMIT_FILE" ]; then
      SHA="$(tr -d '\r\n' < "$COMMIT_FILE")"
    fi
  fi
fi
SHA="${SHA:-manual-$(date +%Y%m%d%H%M%S)}"

# 源码目录里可能带 compose 文件；等新镜像构建成功后再同步，避免构建失败却改了线上 compose。
REPO_COMPOSE="$(find "$SRC_DIR" -type f -name docker-compose.prod.yml | head -n 1 || true)"

if [ -z "$REPO_COMPOSE" ] && [ ! -f "$COMPOSE_DIR/docker-compose.prod.yml" ]; then
  echo "[deploy] 缺少 $COMPOSE_DIR/docker-compose.prod.yml" >&2
  exit 1
fi
if [ ! -f "$COMPOSE_DIR/.env" ]; then
  echo "[deploy] 缺少 $COMPOSE_DIR/.env" >&2
  exit 1
fi

cd "$COMPOSE_DIR"

# 基镜像必须已在本地：服务器拉不到外部镜像源，缺了会构建失败。
BASE_IMAGE="$(awk '/^FROM /{print $2; exit}' "$DOCKERFILE")"
if ! docker image inspect "$BASE_IMAGE" >/dev/null 2>&1; then
  echo "[deploy] 本地缺少基镜像 $BASE_IMAGE，无法在服务器构建；请先离线导入该镜像" >&2
  exit 1
fi

NEW_IMAGE="nongyu-backend:${SHA}"
LATEST="nongyu-backend:latest"

WORK="$(mktemp -d "${COMPOSE_DIR}/.deploy-XXXXXX")"
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

mkdir -p "$WORK/bin"
cp "$SERVER_BIN" "$WORK/bin/server"
cp "$DOCKERFILE" "$WORK/Dockerfile.bin"

echo "[deploy] 构建镜像 ${NEW_IMAGE} ..."
docker build -f "$WORK/Dockerfile.bin" -t "$NEW_IMAGE" "$WORK"

# 镜像构建成功后再同步 compose；旧文件先备份。
if [ -n "$REPO_COMPOSE" ]; then
  if [ ! -f "$COMPOSE_DIR/docker-compose.prod.yml" ]; then
    cp "$REPO_COMPOSE" "$COMPOSE_DIR/docker-compose.prod.yml"
    echo "[deploy] 已写入 docker-compose.prod.yml"
  elif ! cmp -s "$REPO_COMPOSE" "$COMPOSE_DIR/docker-compose.prod.yml"; then
    cp -p "$COMPOSE_DIR/docker-compose.prod.yml" \
      "$COMPOSE_DIR/docker-compose.prod.yml.bak-$(date +%Y%m%d%H%M%S)"
    cp "$REPO_COMPOSE" "$COMPOSE_DIR/docker-compose.prod.yml"
    echo "[deploy] 已更新 docker-compose.prod.yml（旧文件已备份）"
  fi
fi

# 记录回滚点：当前正在运行的 server 容器用的是哪个镜像 ID。
ROLLBACK_ID="$(docker inspect -f '{{.Image}}' nongyu-server 2>/dev/null || true)"
if [ -n "$ROLLBACK_ID" ]; then
  echo "[deploy] 回滚点: ${ROLLBACK_ID:0:12}"
fi

docker tag "$NEW_IMAGE" "$LATEST"

rollback() {
  echo "[deploy] 部署失败，开始回滚 ..." >&2
  if [ -n "${ROLLBACK_ID:-}" ]; then
    docker tag "$ROLLBACK_ID" "$LATEST" || true
    docker compose -f docker-compose.prod.yml up -d --no-deps --force-recreate server || true
    echo "[deploy] 已回滚到上一版本" >&2
  else
    echo "[deploy] 没有回滚点（首次部署），保留现场" >&2
  fi
}
trap 'rollback' ERR

echo "[deploy] 重建 server 容器 ..."
docker compose -f docker-compose.prod.yml up -d --no-deps --force-recreate server

# 健康检查必须探宿主机映射端口 3000（容器内是 8080），不要用 8080。
echo "[deploy] 等待健康 http://127.0.0.1:3000/healthz (最多 90s) ..."
ok=0
for _ in $(seq 1 90); do
  if curl -fsS --max-time 2 http://127.0.0.1:3000/healthz >/dev/null 2>&1; then
    ok=1
    break
  fi
  sleep 1
done

if [ "$ok" -ne 1 ]; then
  echo "[deploy] 健康检查超时" >&2
  docker logs --tail 50 nongyu-server >&2 || true
  false
fi

trap - ERR
echo "[deploy] 部署成功: ${SHA}"
docker compose -f docker-compose.prod.yml ps --format 'table {{.Name}}\t{{.Status}}'
