# OAuth 2.1 授权服务与 MCP 资源（INT-222）

Fast Ship 作为 OAuth 2.1 授权服务器，保护 MCP 资源 `{PublicURL}/mcp`。本篇记录
授权服务核心（数据模型、令牌族、发现端点、失效模型）、`/mcp` 协议端点与 Web
授权面。

实现分布：`server/internal/model/oauth.go`、`server/internal/repository/oauth.go`、
`server/internal/service/oauth.go`、`server/internal/handler/oauth.go`（含 `/mcp`
端点与工具宿主 `service/mcp.go`、鉴权中间件 `middleware/mcp_auth.go`）。路由装配在
`router.Setup`（协议端点挂根路径）与 `cmd/server/main.go`。浏览器授权页是 SPA
路由 `web/src/routes/oauth/authorize.tsx`（未登录经 `?next=` 回跳，登录后选择
项目与读写档）；设置页「已授权的应用」在 `web/src/routes/settings/oauth-apps.tsx`。

## 基址与资源标识

- 所有对外 URL（issuer、发现文档、端点地址）一律基于部署公开基址
  `DeploymentSettingsService.PublicURL(ctx)`（INT-129：数据库非空值 > config.yaml
  回落 > 空串），去尾斜杠后拼装。**不新增任何 config 字段**；未配置 public_url
  时发现端点返回 503。
- 资源标识：`{base}/mcp`（`service.OAuthResourcePath`）。设置页「已授权的应用」
  顶部展示这个拼好的地址并提供复制按钮（取 `GET /api/deployment/settings`，
  该接口所有登录用户可读）；public_url 未配置时只提示去「部署」页填写，不展示
  半截地址。
- issuer：`{base}` 本身；`/.well-known/oauth-authorization-server` 挂在根路径下
  （不在 /api 下），issuer 根路径即可发现。

## 发现端点（公开，不进 openapi.yaml）

| 端点 | 规范 | 内容 |
| --- | --- | --- |
| `GET /.well-known/oauth-protected-resource` | RFC 9728 | `resource`、`authorization_servers:[{base}]` |
| `GET /.well-known/oauth-protected-resource/mcp` | RFC 9728 §3.1 | 同上（路径变体，同一份 JSON） |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 | `issuer`、`authorization_endpoint:{base}/oauth/authorize`、`token_endpoint`、`registration_endpoint`、`response_types_supported:["code"]`、`grant_types_supported:["authorization_code","refresh_token"]`、`code_challenge_methods_supported:["S256"]`、`token_endpoint_auth_methods_supported:["none"]` |

`authorization_endpoint` 指向 `{base}/oauth/authorize`——这是后续 Web 授权页的
浏览器地址；当前已实现的 JSON 预取/提交数据面在 `/api/oauth/authorize`
（JWT，走 Fast Ship envelope，进 openapi.yaml）。

两条元数据都**不声明 `scopes_supported`**（RFC 9728 §2 与 RFC 8414 §2 里都是可选
字段，后者只把它列为 RECOMMENDED）：本服务的 scope 由用户在同意页勾选的项目与
只读/读写档决定（`project:<uuid>:read|write`），发现阶段列不出真实取值；写
`project:<uuid>:…` 模板会被客户端当成真实 scope 名。初始 401 挑战同理不带
`scope` 参数，签发后的实际 scope 随 token 响应返回。

RFC 8414 §2 里唯一必填的能力键是 `response_types_supported`，缺键时客户端直接
拒绝；其余三项虽为可选，省略会回落到缺省值（`grant_types_supported` 缺省含
`implicit`、`token_endpoint_auth_methods_supported` 缺省 `client_secret_basic`），
与本服务「公开客户端 + 强制 PKCE」不符，所以四项都显式声明。早先写成
`response_types` 等错键，MCP 客户端（Pi 用官方 SDK）按规范键校验，缺键即视为不
支持，于是 `pi mcp login fast-ship` 在发现阶段报 `Invalid response_types_supported`
（INT-245）。

两个 protected-resource 地址（根路径与 `/mcp` 路径变体）返回同一份 JSON，
`resource` 都是 `{base}/mcp`。这两条 well-known 路由以**站点根部署**为前提：
`public_url` 带路径前缀时（如 `https://host/fastship`），RFC 9728 §3.1 的自动发现
地址是 `/.well-known/oauth-protected-resource/fastship/mcp`，需要反向代理显式
映射，当前不自动支持（不在 A 段范围）。

## 动态客户端注册（RFC 7591）

`POST /oauth/register`，无认证。仅接受公开客户端：

- `redirect_uris` 非空，每条必须是 https，或 http 回环地址
  （127.0.0.1 / localhost / [::1]，任意端口，RFC 8252），不得带 fragment。
- `token_endpoint_auth_method` 只接受 `"none"`（或缺省）。
- 其余字段（software_id 等）忽略；不存 client_secret。
- 返回 201 + `client_id`（Base62 随机串，即主键）、`client_id_issued_at`、
  `redirect_uris`、`token_endpoint_auth_method:"none"`。
- 错误按 RFC 7591：400 `{"error":"invalid_redirect_uri"|"invalid_client_metadata"}`。

## Scope 编码与权限模型

- `project:<uuid>:read` 与 `project:<uuid>:write`，write 隐含 read
  （`service.ScopeHasRead/ScopeHasWrite`；write 条目只落 write，不重复落 read）。
- 授权页提交选中的项目集合 + 全局读写档（`write` bool），服务端
  `BuildOAuthScopes` 排序去重后算出空格分隔的 scope 串。
- `project_ids` 必须全部属于当前用户且非空（40013/40014），权限不得超出授权集合。
- 重授权（同 user+client 再次授权）覆盖 scope 并复活吊销标记：授权总账一行
  `(user, client)`，`oauth_authorizations` 上有唯一索引；`created_at` 同步刷新为
  最近一次授权时间（「已授权的应用」展示语义）。scope 集合发生变化（含缩权）时，
  同一事务内吊销该授权名下全部旧 access/refresh 令牌并作废未消费旧授权码——
  否则旧令牌仍持变更前 scope，权限超出本次授权档。

## 授权码流程

1. `GET /api/oauth/authorize`（JWT）：校验客户端存在、redirect_uri 与注册精确
   匹配、PKCE 仅 S256、challenge 合法 base64url（43–128 字符）；返回
   `{client_name, projects:[{id,name}]}` 供授权页勾选。
2. `POST /api/oauth/authorize`（JWT）：同一事务里 upsert 授权 + 写授权码
   （10 分钟有效、单次使用、只存 SHA-256 哈希），返回
   `{redirect: "<redirect_uri>?code=..&state=.."}`（state 原样带回）。
   事务闭包只用 tx（单连接池规则，见 auth.md）。
3. `POST /oauth/token`，`grant_type=authorization_code`：client_id 取 form 或
   Basic；校验 PKCE（`BASE64URL(SHA256(verifier))` 与 challenge 常数时间比较）、
   redirect_uri 一致、码未过期未使用；消费码是原子条件更新
   （`used_at IS NULL` 才置位，重放 RowsAffected=0 直接拒绝）且授权未被吊销；
   整个兑换在同一事务内。

## 令牌族

| 令牌 | 前缀 | 有效期 | 存储 |
| --- | --- | --- | --- |
| MCP access token | `fsm_` | 1 小时 | SHA-256（哈希去掉前缀的原文），唯一索引 |
| OAuth refresh token | `fsn_` | 30 天 | 同上 |
| 授权码 | 无前缀 | 10 分钟 | 同上，单次使用 |

- 与既有 `fsk_`（API Key）、`fsr_`（审查 Agent 运行令牌）互不重叠。
- access 行记 `token_version`（签发时用户 token_version 快照）与
  `authorization_id`（吊销联动键）；refresh 行同构。
- token 响应按 RFC 6749 §5.1：`access_token`、`token_type:"Bearer"`、
  `expires_in:3600`、`refresh_token`、`scope`，带 `Cache-Control: no-store`。

## refresh 轮换与栅栏

- `grant_type=refresh_token`：校验未吊销未过期、client 匹配、请求 scope 不超出
  原授权（`invalid_scope`；write 隐含 read，持 `:write` 请求只读属降权不算越界）、
  用户 `token_version` 未变（改密即拒，双保险覆盖
  吊销扫描窗口）。轮换 = 条件吊销旧行（`RowsAffected=1` 才继续，与
  `RefreshTokenRepository.Rotate` 同型栅栏）+ 同事务签发新对；并发轮换/改密
  抢先吊销旧行后整体失败，不产生新行。请求带 scope 时新令牌按请求收窄
  （RFC 6749 §6），不带则沿用原授权 scope。

## 访问令牌校验（资源服务器）

`OAuthService.ValidateAccessToken(ctx, rawToken)`：哈希命中（行查询已过滤
revoked/expired）→ `AuthService.IsTokenVersionCurrent` 通过。返回
`{user_id, client_id, authorization_id, scopes, token_version, expires_at}`，
供后续 `/mcp` 中间件做 scope 级鉴权（write 隐含 read）。

## 失效模型

- **改密联动**：`AuthService.UpdatePassword` → `UpdatePasswordAndRotateSessions`
  的同一事务内（经 `SetOAuthService` 注入的钩子，闭包只用 tx）吊销该用户全部
  OAuth 授权、access 与 refresh 令牌。access 的版本自增机制本身已使快照比对
  失效，refresh 靠显式吊销 + 轮换时的版本比对双保险。未注入 OAuthService 时
  改密不触碰 OAuth 表（既有测试与构造路径不受影响）。
- **吊销授权**：`DELETE /api/oauth/authorizations/:id`（仅本人）：同一事务置
  授权 `revoked_at` 并吊销该 `authorization_id` 下全部令牌，即时生效；清单
  只显示未吊销授权。
- **授权码重放**：原子消费栅栏拒绝，`invalid_grant`。
- 明文令牌/授权码不落日志：日志只记 client_id、user_id、authorization_id 等
  元信息。

## 响应格式约定

- 协议端点（`/oauth/register`、`/oauth/token`、`/.well-known/*`）按 RFC 原生
  格式返回，**不套** Fast Ship envelope，也**不进** openapi.yaml。
- 管理 API（`/api/oauth/authorize` GET/POST、`/api/oauth/authorizations`
  GET/DELETE-by-id）按 Fast Ship envelope，进 openapi.yaml（仅 JWT）。

## /mcp 协议端点（本任务续写）

实现分布：`server/internal/handler/mcp.go`（HTTP 端点）、
`server/internal/service/mcp.go`（工具层与 scope 强制）、
`server/internal/middleware/mcp_auth.go`（Bearer 挑战中间件）、
`server/internal/middleware/mcp_cors.go`（协议端点的来源校验与跨域响应头）。
路由装配在 `router.Setup`：协议端点由 `middleware.MCPProtocolRoutes`
（`{Path, Methods, AnyMethod}` 表）驱动循环注册，同一张表也是
`middleware.IsMCPCORSPath` 的判定来源——全局 CORS 跳过哪些路径、哪些路径挂
`MCPOriginCORS`、每条路径允许多少种方法，只有一处真源；表与 handler 映射不
一致时启动即 panic。`/mcp` 用 `AnyMethod`（`r.Any` + `RequireMCPToken`），其
余端点是静态方法 + `OPTIONS` 预检入口，与 Web 面板（NoRoute 回落）无冲突。

### SDK 与选型

- `github.com/modelcontextprotocol/go-sdk v1.8.0`（官方 Go SDK；proxy 可拉，
  API 面稳定，Streamable HTTP + 无状态模式原生支持）。
- `mcp.NewStreamableHTTPHandler` 挂 `/mcp`，**无状态模式**（`Stateless: true`）：
  不分配 `Mcp-Session-Id`，每个 POST 经 per-request factory（`svc.NewServer`）
  构造绑定当前用户 scope 的 server，令牌吊销/改密即时生效，也无跨用户
  session 劫持面；GET/DELETE 按 SEP-2567 返回 405。`JSONResponse: true` 让
  工具调用以 application/json 直返，不经 SSE。
- `DisableLocalhostProtection: true`：生产部署通常由同机反代经回环地址转发
  （Host 是公网域名），SDK 默认 DNS rebinding 防护会把这种部署整体 403。
  本端点强制 Bearer 令牌，无令牌请求只得到 401 挑战，浏览器侧 rebinding
  拿不到任何数据，防护收益为零。
- server 名 `fast-ship`（`service.MCPServerName`），版本 `1.0.0`
  （`service/mcp.go` 内独立维护，站内无全局版本常量）。

### 协议版本

经 `ServerOptions.SupportedProtocolVersions` 明确发布 **2026-07-28**、
**2025-11-25**、**2025-06-18**（`service.MCPSupportedProtocolVersions`：发布
白名单 `mcpPublishedProtocolVersions` 与 SDK `SupportedProtocolVersions()` 的
**交集**——SDK 新增的更新版本要先确认适配层语义才进白名单，SDK 不认识的版本
不会交给它；交集为空说明协议面已不兼容，启动即 panic）。后果：

- legacy 客户端照旧 `initialize`（协商到 2025-11-25 / 2025-06-18），
  `notifications/initialized` 回 202 Accepted 且无 body；
- modern 客户端用 `server/discover` + `_meta` 三元组，`tools/list` 照常；
  `_meta` 协议版本与 `MCP-Protocol-Version` 头不一致 → 400 / `-32020`，
  2026-07-28 上的未知 RPC → 404 / `-32601`；
- 端点不做 JSON-RPC 批处理：请求体是数组（首个非空白字符 `[`）时在 SDK
  分派前直接 400 / `-32600`，其中任何工具都不会被执行（SDK 只在协议版本
  ≥ 2025-06-18 时拒绝批处理，缺版本头时会按 2025-03-26 放行，所以这层在
  适配器里兜底）；
- GET/DELETE 由 transport 返回 405 + `Allow: POST`，不分配 `Mcp-Session-Id`。

### 鉴权挑战（RFC 6750）

- `Authorization: Bearer <token>` 缺失或校验失败 → 401；`WWW-Authenticate:
  Bearer resource_metadata="{BaseURL}/.well-known/oauth-protected-resource"`，
  有令牌但无效时附加 `error="invalid_token"`；body 为简短文本
  （`Unauthorized`），**不套** Fast Ship envelope。
- 仅接受 `fsm_` 前缀；其他令牌（含 `fsk_`/JWT）直接按无效处理，不进哈希
  查询，不落日志明文。校验走 `OAuthService.ValidateAccessToken`（scope 行、
  过期、吊销、token_version），通过后把 `OAuthAccessTokenInfo` 注入请求
  context（`service.ContextWithMCPAuth`），工具层经 `MCPAuthFromContext` 取用。

### 跨域来源（Origin/CORS）

`/mcp`、两份 protected-resource 元数据、授权服务器元数据、`/oauth/register`
与 `/oauth/token` 这六条路径**绕过**站内 REST 的全局 `Access-Control-Allow-Origin:
*`（`middleware.CORS` 按 `IsMCPCORSPath` 跳过），改用
`middleware.MCPOriginCORS`：

- 允许来源只有两条：部署公开基址 `public_url` 的 origin（每次请求现取
  `DeploymentSettingsService` 生效值，`public_url` 带路径前缀时只取 origin），
  以及 `server.mcp_allowed_origins`（YAML 字符串列表，默认空；也可用逗号分隔
  的 `FAST_SHIP_SERVER_MCP_ALLOWED_ORIGINS`）。**绝不**用请求 Host 或
  `X-Forwarded-*` 当允许来源。
- 配置项每条只能是不含路径的 origin；http 仅允许 `localhost` / `127.0.0.1` /
  `[::1]`，不支持通配符与用户信息，非法条目**启动即报错**
  （`config.NormalizeOrigin`）。比较前两边都归一为 `scheme://host[:port]`
  （小写、省略默认端口）。`public_url` 派生的那条来源不套 https 限制：它
  就是本站自己的 origin，`public_url` 是 http 时本站也确实是 http。
  尾点主机名（`https://a.example.com.`）与带前导零的端口（`:0443`）也报错：
  它们与浏览器送来的 Origin 永不相等，写进白名单等于配了不生效。
- 没有 `Origin` 的原生客户端（CLI、Pi）行为不变。带 `Origin` 时：重复、
  `null`、非法或未在允许列表内 → **在 Bearer 鉴权之前** 403。
- 合法预检（`OPTIONS` + `Origin` + `Access-Control-Request-Method`）同样在
  Bearer 之前 204，方法按路由实际支持的能力开放（`/mcp` 只有 POST；元数据
  只有 GET；注册与换令牌只有 POST），请求头白名单固定为
  `Accept, Authorization, Content-Type, MCP-Protocol-Version, Mcp-Method,
  Mcp-Name`。不符合方法或请求头的预检 403：方法必须唯一且逐字匹配（HTTP
  方法大小写敏感，`post` 不算 `POST`），请求头列表里的空项同样拒绝。
- 缺 `Origin` 或缺 `Access-Control-Request-Method` 的 `OPTIONS` 不是预检，
  一律 404（与注册专用预检路由之前一致），不送进协议处理。
- 精确回显请求里的**原始** `Origin`（不回声归一化值，避免与浏览器自己算的
  origin 在大小写/显式默认端口上不一致）+ `Vary: Origin`——**每个**响应都带
  这条 Vary（包括没有 Origin 的原生请求），否则共享缓存会把无 Origin 的副本
  回放给浏览器的跨源请求，表现成 CORS 失败。`OPTIONS` 的响应统一另带
  `Vary: Access-Control-Request-Method/Headers`；**不是预检**的那个 `404` 还带
  `Cache-Control: no-store`，免得被缓存的 404 顶掉真正的预检。合法预检 `204`
  特意不带 `no-store`，`Access-Control-Max-Age: 600` 才生效（浏览器可以缓存
  预检结果，不必每次重发）。
- 实际请求响应带 `Access-Control-Expose-Headers: WWW-Authenticate`，不开
  credentials、不用 `*`，浏览器里的客户端才读得到 401/403 挑战。被拒的预检与
  被拒的实际请求都是 403 + `no-store`、不回显 Origin、不写任何
  `Access-Control-Allow-*`（预检三条 `Vary`，实际请求一条 `Vary: Origin`）。
  不声明当前未用的 `Mcp-Param-*`。

### scope 不足的 403 挑战

工具层把「真正的 OAuth scope 不足」与普通工具失败分开：前者返回类型化的
`*service.MCPInsufficientScopeError`（带所需 scope）并按请求记录到
`service.MCPToolErrorRecorder`（随请求 context 传给 per-request server），
HTTP 适配器（`handler.MCPHandler` 的响应包装器）在 SDK **首次写出 JSON
之前**把这条 `tools/call` 改成：

- 状态 `403`，`Cache-Control: no-store`，响应体 `{"error":"insufficient_scope"}`
  （丢弃 SDK 的工具错误体）；
- `WWW-Authenticate: Bearer error="insufficient_scope", scope="…",
  resource_metadata="{BaseURL}/.well-known/oauth-protected-resource"`。

挑战里的 `scope` 是「本令牌中用户仍可访问的项目 scope」与「本次所需
scope」的并集：同项目 write 覆盖 read，去重排序（`buildMCPChallengeScope`）；
用户已无权访问的项目不进挑战。挑战只在确认用户对目标项目有访问权之后
给出；不属于用户或不存在的对象仍走不泄露归属的「项目不存在」。

普通参数、业务与服务错误保持 SDK 语义（200 + `result.isError`）；无效令牌
仍是 401 `invalid_token`。适配器只限定单条 `tools/call` 的 JSON 响应，
不按文案猜错、不重编业务请求、不缓冲 SSE。

### 授权页与登录页的响应头

`/oauth/authorize` 与 `/login` 的 HTML（授权错误状态也是同一份 SPA HTML）加
`Content-Security-Policy: frame-ancestors 'none'` 与 `X-Frame-Options: DENY`；
`/oauth/authorize` 与带 `?next=/oauth/authorize…` 的登录页额外
`Cache-Control: no-store`（`/api/oauth/authorize` 的预取与提交响应同样
`no-store`，提交结果里带着授权码回跳地址）。其余站内页面（`/`、`/dashboard`
等）的响应头不变（`router/web.go` 的 `applyAuthPageHeaders`）。

两个实现细节：

- 路径判定不区分大小写：前端路由按大小写不敏感匹配，`/OAuth/Authorize`
  同样会渲染授权页，必须拿到同一套头。
- 我们这条 CSP 以**独立的一条策略追加**（多条 CSP 头同时生效），不拼接进
  已有策略：段式拼接里已有的 `frame-ancestors 'self'` 会长期赢过追加的
  `'none'`。

### 第一期工具（`fastship_` 前缀）

命名选 `fastship_`：工具名字符集（字母/数字/`_-.`）允许下划线，与模块语义
同源可读。

| 工具 | 作用 | scope |
| --- | --- | --- |
| `fastship_list_issues` | 按 project 列 issue（state/q/label 过滤 + 分页） | `project:<id>:read` |
| `fastship_get_issue` | Issue 详情 | `project:<id>:read` |
| `fastship_create_issue` | 创建 internal issue（title/body/workflow_status） | `project:<id>:write` |
| `fastship_update_issue` | 更新标题/正文/标签（缺省字段不修改） | `project:<id>:write` |
| `fastship_close_issue` | 关闭（reason 可选 completed/not_planned） | `project:<id>:write` |
| `fastship_reopen_issue` | 重开 | `project:<id>:write` |
| `fastship_add_comment` | 发 issue 评论 | `project:<id>:write` |

- scope 判定：项目 id 从工具入参（list/create）或 issue 归属（其余，经
  `IssueService.Get` 顺带完成归属校验）解析；write 隐含 read。判定顺序是
  **先归属、后 scope**：不属于当前用户或不存在的对象走原有「项目不存在」
  错误（不泄露归属，也不给挑战）；只有确认访问权后才可能判定 scope 不足。
- 全部以授权用户身份走 IssueService（与 JWT 同一条链），不走 API Key 路径。
- **硬边界**：不登记进站内机器人动作注册表（INT-195/INT-202），不接入
  机器人工具循环（INT-101），不碰 `bot_*` 文件。

### 已知限制

- 令牌清理：`oauth_access_tokens`/`oauth_refresh_tokens` 吊销与过期行、
  `oauth_authorization_codes` 已用行尚无后台清扫（对齐
  `refreshTokenRepo.CleanExpired` 的做法，待后续任务）。
- 无状态模式不支持 server→client 请求（sampling/roots/elicitation）与独立
  SSE 流；第一期工具均为请求-响应型，不受影响。
- `fastship_list_issues` 的关键词搜索依赖 FTS 表，生产可用；无状态会话不
  保留游标，深翻页按 page/page_size 逐页拉。

## 后续候选（未排期）

- 令牌清理：`oauth_authorization_codes` 过期/已用行与吊销令行的后台清扫
  （对齐 `refreshTokenRepo.CleanExpired` 的做法）。
