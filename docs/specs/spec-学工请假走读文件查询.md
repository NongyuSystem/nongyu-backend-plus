# Spec：学工 PC 子应用接入（请假申请 / 校外住宿（走读） / 文件查询）

> 更新：2026-12-22。实现落点：`internal/school/xsgz/portal*.go`、
> `internal/app/assemble_domains.go`。前端对接文档见客户端仓库
> `docs/后端已就绪-学工请假走读文件查询对接.md`。

## 1. 背景与范围

学工系统 PC 门户把多个业务做成 qiankun 微前端（`/subapp/<name>/`），服务列表
（`/gateway/xg-agg-pc/service/list`）里对应：

| 服务 | serviceUrl | subapp | appKey |
| --- | --- | --- | --- |
| 请假申请 | `/leave` | `/subapp/leave/` | `zovecenter-saip-xg-app-leave` |
| 校外住宿（走读） | `/extern` | `/subapp/extern/` | `zovecenter-saip-sg-app-day-boarder` |
| 文件查询 | `/fileQuery` | `/subapp/fileQuery/` | `zovecenter-saip-xg-app-file-look-manage` |

本期接入学生端可用的查询与申请操作：
- **文件查询**：列表、详情、PDF 逐页资源组、受保护预览（data URL）。只读。
- **请假**：配置、我的请假列表、假条详情；申请、修改、撤销、销假原样转发；
  受保护附件上传代理。
- **校外住宿（走读）**：当前批次、我的申请列表、申请详情、安全责任承诺书；
  新建/修改申请、流程 next、承诺书保存原样转发；受保护附件上传代理。

**不在本期**：教师/辅导员侧的审批接口（`leaveActivity/through`、`batch-*`、
`student-apply/page-list` 等）。这些在真机账号上会返回 403「API 接口资源未授权」。

## 2. 凭据与上游（2026-12-22 实测）

- 复用 `TGTManager` 保管的 `go-admin-tgt` → `xsgz.FetchToken` 换 token。
- **PC 子应用要求 token 先 EnterHall**：不先调
  `/gateway/xg-agg-pc/user/checkUserAndGetUserLevel` + `/user/enterHall`，子应用
  接口会返回 `500 验证权限异常`（已实测）。
- 子应用请求头：
  - `H-Zove-Source`：请假 `20000`、文件查询 `20000`、走读 `30000`
  - `H-Zove-TenantId`：`XG`
  - `H-Zove-AppKey`：对应子应用 appKey
  - `H-Zove-UserLevel`：`XS`
  - `H-Zove-Token`：换出来的 token
- 请求前缀：`/gateway/<appKey>/...`；**走读 appKey 是 `...-sg-app-day-boarder`**
  （不是 xg）。文件查询前端默认 AppKey 字符串带一个零宽空格，实际用的 appKey
  是干净值 `zovecenter-saip-xg-app-file-look-manage`。
- 受保护文件预览：`/oss/public/preview?resourceId=` 需要浏览器 cookie，后端
  调不通；改用 `biz-common/protected-file-preview?filePath=<资源uuid>`，返回
  `data:image/...;base64,...`（已验证）。

## 3. 对外接口

全部要求 App 会话（`Authorization: Bearer`）+ NY1 签名；身份只来自会话上下文。
**读接口直接返回上游 `data`（原样 JSON）；写接口统一返回 `{"ok":true,"data":...}`**。

### 3.1 文件查询（只读）

| 方法与路径 | 上游 | 说明 |
| --- | --- | --- |
| `POST /school/xsgz/file-query/list` | `look-file/page-list` | JSON 体原样转发（`currentPage` / `pageSize` / `key` 等），返回分页对象 |
| `POST /school/xsgz/file-query/detail` | `look-file` | JSON 体必须有 `uuid`（可带 `key`），返回文件详情 |
| `GET /school/xsgz/file-query/resources?groupUuid=` | `biz-common/list-group-resource` | `groupUuid` 取详情里的 `pdfImageFileUuid`；返回资源数组 |
| `GET /school/xsgz/file-query/preview?resourceUuid=` | `biz-common/protected-file-preview` | `resourceUuid` 取 resources 元素的 `uuid`（或非 PDF 的 `fileUuid`）；返回 `{"dataUrl":"data:image/...;base64,..."}` |

### 3.2 请假

| 方法与路径 | 上游 | 说明 |
| --- | --- | --- |
| `GET /school/xsgz/leave/config` | `leaveConfig/queryLeaveConfig` | 配置对象 |
| `POST /school/xsgz/leave/list` | `leaveInfo/page` | JSON 体原样转发（分页/筛选条件） |
| `POST /school/xsgz/leave/detail` | `leaveActivity/detail` | JSON 体必须有 `uuid`；缺省补 `queryDto:{}`、`isExtend:0` |
| `PUT /school/xsgz/leave/apply?handleType=XS01` | `leaveActivity/apply/{handleType}` | `handleType` 缺省 `XS01`；JSON 体原样转发 |
| `PUT /school/xsgz/leave/modify` | `leaveInfo/modify` | JSON 体原样转发 |
| `PUT /school/xsgz/leave/cancel` | `leaveInfo/cancelLeave` | JSON 体原样转发 |
| `PUT /school/xsgz/leave/report-back` | `leaveInfo/reportBack` | JSON 体原样转发 |
| `POST /school/xsgz/leave/attachment` | `biz-common/protected-file-upload` | multipart：`file`（兼容 `files`）+ 可选 `groupId`；上限 20 MiB |

### 3.3 校外住宿（走读）

| 方法与路径 | 上游 | 说明 |
| --- | --- | --- |
| `GET /school/xsgz/day-boarder/batch` | `student-apply/batch-list` | 当前申请批次（含 `batchApplyState`、`flowBranchNo`、`fileGroupUuid` 等） |
| `GET /school/xsgz/day-boarder/my-applications` | `student-apply/my-apply-list` | 我的申请数组 |
| `GET /school/xsgz/day-boarder/application?uuid=` | `student-apply/{uuid}` | 申请详情 |
| `POST /school/xsgz/day-boarder/apply` | `student-apply/apply` | 新建申请，JSON 体原样转发 |
| `PUT /school/xsgz/day-boarder/apply` | `student-apply` | 修改申请，JSON 体原样转发（body 含 `uuid`） |
| `POST /school/xsgz/day-boarder/next` | `student-apply/next` | 流程下一步，JSON 体原样转发 |
| `GET /school/xsgz/day-boarder/safety-letter` | `student-apply-safety-letter` | 安全责任承诺书 |
| `POST /school/xsgz/day-boarder/safety-letter` | `student-apply-safety-letter` | 新建保存，JSON 体原样转发 |
| `PUT /school/xsgz/day-boarder/safety-letter` | `student-apply-safety-letter` | 修改保存，JSON 体原样转发 |
| `POST /school/xsgz/day-boarder/attachment` | `biz-common/protected-file-upload` | 同请假附件代理（走读子应用） |

## 4. 错误码

| HTTP | code | 含义 |
| --- | --- | --- |
| 401 | `unauthorized` | 没有 App 会话 |
| 401 | `school_auth_required` | 无可用学校 tgt / tgt 被拒 / 学工 token 连续 401 → 重新学校登录 |
| 400 | `invalid_params` | 缺必填字段（uuid / groupUuid / resourceUuid）、uuid 或 handleType 非法、请求体非 JSON 对象、multipart 非法 |
| 400 | `request_rejected` | 写接口的学工业绩业务拒绝；`message` 取上游可读文案（截断 200 字） |
| 404 | `not_found` | 预览资源不存在或不可预览 |
| 413 | `payload_too_large` | 请求体 > 64 KiB 或附件 > 20 MiB |
| 502 | `upstream_error` | 学工不可达 / 响应异常 / 权限不足（403） |
| 500 | `internal_error` | 内部错误 |

## 5. 安全与边界

- 只操作**本人**数据：userID 只来自身份上下文，不接受 query/body 的 userID。
- 申请/修改/撤销/销假等写操作只做形状校验与**原样转发**，不生成内容、不替用户伪造；
  请求体字段与学工 PC 前端一致（前端按学工表单构造）。
- 附件上传经后端转发但不落库（不在后端保留副本），单文件上限 20 MiB。
- 读接口不缓存；token 在本进程内存缓存 10 分钟，每个新 token 只做一次 EnterHall；
  上游 401 时丢弃缓存换新 token 并重新 EnterHall，重试一次。
- 出站只打 `auth.sicau.edu.cn` 与 `xsgz.sicau.edu.cn`（统一 Doer 白名单约束）。

## 6. 验收

- 单测：`go test ./internal/school/xsgz/` 覆盖子应用请求头/路径（含走读 30000 源、
  文件查询 appKey、资源组路径）、EnterHall 每 token 一次、401 换 token 重试、
  handler 的鉴权/参数校验/写接口错误映射。
- 本地真实验证（2026-12-22，用户 570 的本地 tgt）：
  - `leave/config`、`leave/list` 200；`leave/detail` 缺 uuid 400；
    `leave/apply` 非法 handleType 400。
  - `day-boarder/batch` 200（返回当前「2026-2027学年第一学期在外住宿（走读）申请」批次）、
    `my-applications` 200（[]）、`safety-letter` 200、非法 uuid 400。
  - `file-query/list` 200（2 条）、`detail` 200、`resources` 200（PDF 页面资源组）、
    非法 groupUuid 400。
- 未实测真实提交流程（申请/修改/撤销/销假/上传是写操作，联调阶段默认不调学校）；
  字段来自学工前端 JS 与页面代码。
