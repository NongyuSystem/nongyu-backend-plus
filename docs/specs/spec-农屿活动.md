# Spec：农屿活动（独立前端 dist + 动态临时物理表）

> effort ⑨「农屿活动」（2026-12）。落点：`internal/content/activity`、`migrations/0028_activities.sql`、`internal/app/feed_adapter.go`。

## 1. 定位与形态

一个「农屿活动」= **独立前端 `dist` 静态站点（MinIO 托管） + 可选独立物理临时表（动态 `CREATE TABLE act_tmp_<id>`） + 通用临时后端 API**。

- **主表 `activities`**：存标题、摘要、活动解释（`description`）、地点、开始/结束时间、封面在 MinIO 的对象键（`cover_object_key`）、解压后的前端资源目录前缀（`dist_prefix`）、生命周期状态（`draft / published / archived`）、动态表名（`temp_table_name`）、字段白名单（`temp_schema`）、是否限每人一条（`unique_per_user`）及扩展字段（`extra`）。
- **与信息流联动**：活动发布后通过 `app` 编排层 `feedActivityAdapter` 自动双写进 `feed_items`（`source_type = 'activity'`，`feed_at = starts_at`，`expires_at = ends_at`）；下架或删除时从信息流软删下架。

## 2. 前端 `dist` 压缩包上传与流式托管

- 管理员通过 `POST /admin/activities/:id/dist` 上传 `zip` 压缩包（≤ 30 MiB，最多 500 个文件，单文件 ≤ 10 MiB，总解压体积 ≤ 60 MiB）。
- 安全校验：
  - 拒绝以 `/` 开头、含 `..` 或反斜杠的路径（防 Zip Slip）；
  - 自动跳过 `__MACOSX/`，若全部文件包在单一顶层目录（如 `dist/index.html`）则自动剥离该顶层目录；
  - 必须包含 `index.html`；
  - 按扩展名白名单推断 `Content-Type`（`.html/.css/.js/.mjs/.json/.svg/.png/.jpg/.webp/.woff2` 等），解压后的文件写入 MinIO `activities/<id>/dist/<relPath>`。
- 访问路径（仅已发布活动可见）：
  - `GET /activities/:id/page` → `302` 重定向至 `/activities/:id/page/`（确保 HTML 相对路径正确解析）；
  - `GET /activities/:id/page/*filepath` → 流式从 MinIO 代理静态资源（`inline` 渲染，防路径穿越）；
  - `GET /activities/:id/cover` → 流式返回活动封面图。

## 3. 动态物理临时表（安全红线）

- **表名由服务端固定生成**：`act_tmp_<activityID>`（正则 `^act_tmp_[1-9][0-9]*$`），绝不接受客户端自定义表名。
- **字段白名单（`tempSchema`）**：
  - 最多 32 个自定义列；列名严格匹配 `^[a-z][a-z0-9_]{0,31}$`，禁止与系统列（`id` / `user_id` / `created_at` / `updated_at`）冲突；
  - 类型闭集：`text`（`TEXT`）、`int`（`BIGINT`）、`float`（`DOUBLE PRECISION`）、`bool`（`BOOLEAN`）、`json`（`JSONB`）、`timestamp`（`TIMESTAMPTZ`）；
  - 所有表名与列名经白名单校验后双引号引用，**全部记录值均走 pgx 参数化查询**。
- **生命周期**：
  - 创建活动带 `tempSchema` 时自动 `CREATE TABLE IF NOT EXISTS "act_tmp_<id>" (...)`（开启 `uniquePerUser` 时附带 `UNIQUE (user_id)`）；
  - 管理端可 `DELETE /admin/activities/:id/records` 一键 `TRUNCATE` 清空临时表；
  - 管理端 `DELETE /admin/activities/:id` 软删主表并 `DROP TABLE IF EXISTS "act_tmp_<id>"` 销毁临时物理表。

## 4. 端点一览

| 分组 | 方法与路径 | 说明 |
| --- | --- | --- |
| 公开/用户读 | `GET /activities` · `GET /activities/:id` | 已发布活动列表与详情 |
| 静态托管 | `GET /activities/:id/cover` · `GET /activities/:id/page` · `GET /activities/:id/page/*filepath` | 封面与前端 `dist` 资源流式托管 |
| 临时后端 | `GET /activities/:id/records/stats` | 公开统计（总记录数、参与人数） |
| 临时后端（需会话） | `POST /activities/:id/records` · `GET /activities/:id/records/me` | 提交记录（限活动时间窗内）与查看本人记录 |
| 管理端（admin） | `POST/GET/PATCH/DELETE /admin/activities(/:id)` | 活动 CRUD 与软删销毁临时表 |
| 管理端（admin） | `POST /admin/activities/:id/cover` · `.../dist` | 上传封面图 / 前端 `dist.zip` |
| 管理端（admin） | `POST /admin/activities/:id/publish` · `.../unpublish` | 发布（双写进 `feed`）/ 下架 |
| 管理端（admin） | `GET/DELETE /admin/activities/:id/records` | 分页查看导出 / 一键清空临时表 |
