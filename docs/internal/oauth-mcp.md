# OAuth 2.1 授权服务与 MCP 资源（INT-222）

Fast Ship 作为 OAuth 2.1 授权服务器，保护 MCP 资源 `{PublicURL}/mcp`。本篇记录
授权服务核心（数据模型、令牌族、发现端点、失效模型）、`/mcp` 协议端点与 Web
授权面。

实现分布：`server/internal/model/oauth.go`、`server/internal/repository/oauth.go`、
`server/internal/service/oauth.go`、`server/internal/handler/oauth.go`（含 `/mcp`
端点与工具宿主 `service/mcp.go`、鉴权中间件 `middleware/mcp_auth.go`）。路由装配在
`router.Setup`（协议端点挂根路径）与 `cmd/server/main.go`。浏览器授权页是 SPA
路由 `web/src/routes/oauth/authorize.tsx`（页面挂在 `/oauth/consent`；未登录经
`?next=` 回跳，登录后选择
项目与读写档）；设置页「已授权的应用」在 `web/src/routes/settings/oauth-apps.tsx`。

## 基址与资源标识

- OAuth/MCP 协议面的一切对外 URL（issuer、发现文档、端点地址、资源标识）都从
  部署公开基址 `DeploymentSettingsService.PublicURL(ctx)` **派生 HTTPS origin**
  （INT-245 C）：`scheme://host[:port]`，允许尾部 `/`，拒绝非 HTTPS、路径前缀、
  用户信息、query 与 fragment；host 归一为小写、省略默认端口；端口必须是
  规范十进制 1–65535（拒绝 `:0`、越界与前导零），裸 `#` 也视为 fragment。
  **不新增任何 config 字段**。REST/Web 的 `public_url` 语义完全不变（仍可带
  路径前缀、仍可 http），只有协议面按 origin 解释它。
- 不合规时 OAuth/MCP 端点整体返回 503 `temporarily_unavailable`（配置提示由
  Web 显示），不发半截 issuer 或相对 URL。
- 资源标识：唯一资源是 `issuer + /mcp`（`service.OAuthResourcePath`），不存在
  多资源。设置页「已授权的应用」展示这个拼好的地址并提供复制按钮（取
  `GET /api/deployment/settings`，该接口所有登录用户可读）；public_url
  未配置时只提示去「部署」页填写，不展示半截地址。
- issuer 就是该 origin：`/.well-known/oauth-authorization-server` 挂在根路径下
  即可发现。
- `resource` 参数（RFC 8707）：授权请求、换码、刷新都接受；显式值必须逐字
  等于当前规范 URI（否则 `invalid_target`）。**省略时也先取当前 issuer 的规范
  URI，再与授权码/令牌家族里记录的受众逐字比对**——public_url 变更后旧码与
  旧 refresh 不会借省略参数继续兑换。授权码与令牌家族都记录该资源，`/mcp`
  只接受面向这个资源的访问令牌。**不加** JWT
  audience，也不与其他令牌族（`fsk_`/`fsr_`/Web JWT）混用。

## 发现端点（公开，不进 openapi.yaml）

| 端点 | 规范 | 内容 |
| --- | --- | --- |
| `GET /.well-known/oauth-protected-resource` | RFC 9728 | `resource`、`authorization_servers:[issuer]` |
| `GET /.well-known/oauth-protected-resource/mcp` | RFC 9728 §3.1 | 同上（路径变体，同一份 JSON） |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 | `issuer`、`authorization_endpoint:{issuer}/oauth/authorize`、`token_endpoint`、`registration_endpoint`、`response_types_supported:["code"]`、`grant_types_supported:["authorization_code","refresh_token"]`、`code_challenge_methods_supported:["S256"]`、`token_endpoint_auth_methods_supported:["none"]`、`authorization_response_iss_parameter_supported:true` |

`authorization_endpoint` 是**协议入口** `{issuer}/oauth/authorize`：浏览器打开
后由服务端校验参数并跳转 `/oauth/consent`（见下节）。JSON 预取/提交数据面在
`/api/oauth/authorize`（JWT，走 Fast Ship envelope，进 openapi.yaml），只接受
协议入口签发的签名上下文。

两条资源元数据都**不声明 `scopes_supported`**（RFC 9728 §2 与 RFC 8414 §2 里
都是可选字段，后者只把它列为 RECOMMENDED）：本服务的 scope 由用户在同意页勾选
的项目与只读/读写档决定（`project:<uuid>:read|write`），发现阶段列不出真实
取值；写 `project:<uuid>:…` 模板会被客户端当成真实 scope 名。初始 401 挑战
同理不带 `scope` 参数，签发后的实际 scope 随 token 响应返回。

RFC 8414 §2 里唯一必填的能力键是 `response_types_supported`，缺键时客户端直接
拒绝；其余三项虽为可选，省略会回落到缺省值（`grant_types_supported` 缺省含
`implicit`、`token_endpoint_auth_methods_supported` 缺省 `client_secret_basic`），
与本服务「公开客户端 + 强制 PKCE」不符，所以四项都显式声明。早先写成
`response_types` 等错键，MCP 客户端（Pi 用官方 SDK）按规范键校验，缺键即视为
不支持，于是 `pi mcp login fast-ship` 在发现阶段报 `Invalid response_types_supported`
（INT-245）。

两个 protected-resource 地址（根路径与 `/mcp` 路径变体）返回同一份 JSON，
`resource` 都是 `{issuer}/mcp`。协议面以**站点根部署**为前提：issuer 本身就是
origin（不接受路径前缀），发现文档里的端点固定在 origin 根下。若 `public_url`
带路径前缀（例如 `https://host/fastship`），REST/Web 仍按前缀工作，但 OAuth/MCP
协议面会以 503 拒绝启用；要启用协议面，反向代理还必须在 origin 根额外映射
`/oauth/*`、`/.well-known/*` 与 `/mcp`，或把部署迁到独立域名。

## 动态客户端注册（RFC 7591）

`POST /oauth/register`，无认证。仅接受公开客户端：

- `redirect_uris` 非空，每条必须是 https，或 http 回环地址
  （127.0.0.1 / localhost / [::1]，任意端口，RFC 8252），不得带 fragment；
  query 必须能被 `url.ParseQuery` 无损解析（回调拼参数会重写 query）。
- `token_endpoint_auth_method` 只接受 `"none"`（或缺省，归一为 `none`）。
- `response_types` 省略时按 RFC 7591 默认 `["code"]`；显式值只能全是 `code`，
  空数组或不支持的值拒绝。
- `grant_types` 省略时按 RFC 7591 默认 `["authorization_code"]`；显式值必须
  包含 `authorization_code`，可另含 `refresh_token`，其他值拒绝。**只有注册了
  `refresh_token` 的客户端才会拿到刷新令牌**（缺省注册只发 access）。
- 其余字段（software_id 等）忽略；不存 client_secret。
- 返回 201 + `client_id`（Base62 随机串，即主键）、`client_id_issued_at`、
  `redirect_uris`、`token_endpoint_auth_method:"none"`，以及生效的
  `response_types` / `grant_types`（持久化，回显同一组值）。
- 错误按 RFC 7591：400 `{"error":"invalid_redirect_uri"|"invalid_client_metadata"}`，
  说明只用固定 ASCII 文案。
- 本任务前注册的旧记录由一次性迁移回填为
  `response_types=code` + `grant_types=authorization_code refresh_token`，用户
  不必重新注册。

## Scope 编码与权限模型

- `project:<uuid>:read` 与 `project:<uuid>:write`，write 隐含 read
  （`service.ScopeHasRead/ScopeHasWrite`；write 条目只落 write，不重复落 read）。
- **省略 `scope`**（交互选择）：授权页逐项目勾选，未勾选的项目不授予，已选
  默认只读、可显式切读写；服务端 `BuildOAuthScopes` 排序去重后算出 scope 串。
  `project_ids` 必须全部属于当前用户且非空（40013/40014），权限不得超出授权
  集合。
- **传 `scope`**（显式请求）：只接受实际 `project:<UUID>:read|write`，
  按 RFC 6749 §3.3 用单个 SP 分隔（前导/尾随/连续空格、制表符与换行都
  `invalid_scope`；`service.ParseOAuthScope`）。项目 ID 必须是规范 36 位小写
  UUID 字面量，`uuid.Parse` 会接受的 38 字节包裹形态也拒绝。未知、非本人项目或占位符一律 `invalid_scope`
  并统一文案；同项目合并（write 覆盖 read），权限精确到项目与档位。用户在
  同意页只能整组同意或拒绝，**不自动扩大为全项目写**；提交时忽略
  `project_ids` / `write`，以签名上下文里的 scope 为准。
- 实际签发的 scope **始终**随 token 响应返回。
- 重授权（同 user+client 再次授权）覆盖 scope 并复活吊销标记：授权总账一行
  `(user, client)`，`oauth_authorizations` 上有唯一索引；`created_at` 同步刷新为
  最近一次授权时间（「已授权的应用」展示语义）。scope 集合发生变化（含缩权、
  扩权）时，同一事务内吊销该授权名下全部旧 access/refresh 令牌并作废未消费
  旧授权码——否则旧令牌仍持变更前 scope，权限超出本次授权档。同档重授权保持
  既有行为（不动旧令牌）。

## 授权请求与用户同意

1. **协议入口** `GET /oauth/authorize`（服务端，不落 SPA）：
   - 先校验 `client_id` 已注册、`redirect_uri` 被该客户端接受；缺失或不匹配
     直接 400（不重定向，防开放重定向）。回调匹配规则见下。
   - 标准参数**重复即拒绝**：client_id、redirect_uri、state 重复（或 state
     超过 512 字节）时无法安全选择回调，直接 400；回调验证通过后其余标准参数（response_type、
     code_challenge、code_challenge_method、scope、resource）重复按
     `invalid_request` 回跳。畸形 query（编码错误）直接 400，不当成「未提供」。
   - 回调已验证后的请求错误按 OAuth `error` 回跳并原样带回 `state` 与
     `iss`（回调地址自带的保留响应键 code/state/error/error_description/
     error_uri/iss 先清掉再拼本次结果）：`response_type` 缺失 → `invalid_request`，不支持 →
     `unsupported_response_type`；PKCE 方法非 S256 或 challenge 不是规范 43 位
     无填充 Base64URL → `invalid_request`；scope 非法 → `invalid_scope`；
     resource 不是唯一规范 URI → `invalid_target`。
   - 成功：签发 **10 分钟有效、独立用途 HMAC 签名**的同意上下文（回调、PKCE、
     state、显式 scope、resource、issuer 全部固定），302 到
     `/oauth/consent?request=…`。登录回跳、同意与拒绝共用这一份上下文。
2. **同意页** `/oauth/consent`（SPA，公开路由）：未登录经 `?next=` 回跳登录页；
   页面只消费签名上下文，不再自行拼装回调/PKCE/state。
3. **管理 API**（JWT，Fast Ship envelope）：
   - `GET /api/oauth/authorize?request=…`：校验签名与有效期、登录后校验项目
     访问权，返回客户端名、账号与项目清单；显式 scope 时返回
     `scopes` + `scope_locked:true`。
   - `POST /api/oauth/authorize`：只接受 `{request, project_ids, write}`——
     签名上下文和用户选择。回调、scope、resource、PKCE 不能被表单替换。
     同一事务 upsert 授权 + 写授权码，返回 `redirect`（含 `code`、`state`、
     `iss`）。事务闭包只用 tx（单连接池规则，见 auth.md）。
4. **拒绝** `GET /oauth/deny?request=…`：只接受未过期的签名上下文，302 回调
   `error=access_denied` + `state` + `iss`。旧的「直接接受原始 client_id /
   redirect_uri」入口已删除。
5. 所有送客户端的成功/拒绝/错误回调都带 `iss=issuer`（RFC 9207），元数据也
   宣告 `authorization_response_iss_parameter_supported:true`。
6. 协议端点错误说明只用固定 ASCII 文案（或省略），Web UI 仍用本地化文案。

### 回调地址匹配

除 HTTP 回环 IP 字面量外**全部逐字精确匹配**：

- HTTP `127.0.0.1` / `[::1]`：仅允许请求端口与注册值不同，scheme、主机、
  路径、query 必须一致（RFC 8252 §7.3 的本机回调）；
- HTTP `localhost` 保留既有精确匹配；
- 其余（含 https）必须完全相同。

授权码记录**实际授权回调**（当次请求的 redirect_uri 原值）。换码时客户端如果
提供 `redirect_uri`，必须与该次值完全相同；不提供则兼容 OAuth 2.1 客户端。
不匹配的 URI 绝不用于重定向。

## 授权码流程

1. 授权提交（见上）在事务内写授权码：10 分钟有效、单次使用、只存 SHA-256
   哈希，记录 scope、实际回调与唯一 resource。**授权码行 ID 就是令牌家族 ID**。
2. `POST /oauth/token`，`grant_type=authorization_code`：client_id 取表单、
   code_verifier 必须是 43–128 位 RFC 7636 unreserved 字符、PKCE
   `BASE64URL(SHA256(verifier))` 与 challenge 常数时间比较、redirect_uri 按上
   规则比对、resource（含省略）与授权码记录一致、码未过期未使用；消费码是
   原子条件更新（`used_at IS NULL` 才置位）。整个兑换在同一事务内。
   PKCE 与回调校验**先于**重用判定：只有能证明持有 verifier 的调用方才能触发
   家族撤销，泄露的旧码不能用来 DoS 有效令牌。
3. 授权码被再次有效提交：撤销该码对应的令牌家族，**先提交撤销**再回
   `invalid_grant`（见「轮换与重用」）。

## 令牌端点收紧

- 只接受 `application/x-www-form-urlencoded`（JSON 等直接 `invalid_request`）；
  公开客户端用表单 `client_id` 标识。
- **移除**忽略密码的 Basic 回退：带 `Authorization` 头、`client_secret`（表单
  或 query 里都算）或重复标准字段（不能让代理追加参数改写令牌归属）都拒绝。
- 成功继续 `Cache-Control: no-store` + `Pragma: no-cache`。
- 任何日志/错误都不输出令牌、授权码或 verifier 明文；日志只记 client_id、
  user_id、family_id 等元信息。

## 令牌族

| 令牌 | 前缀 | 有效期 | 存储 |
| --- | --- | --- | --- |
| MCP access token | `fsm_` | 1 小时 | SHA-256（哈希去掉前缀的原文），唯一索引 |
| OAuth refresh token | `fsn_` | 30 天 | 同上 |
| 授权码 | 无前缀 | 10 分钟 | 同上，单次使用 |

- 与既有 `fsk_`（API Key）、`fsr_`（审查 Agent 运行令牌）互不重叠。
- access / refresh 行记 `token_version`（签发时用户 token_version 快照）、
  `authorization_id`（全授权级吊销联动键）、`family_id`（令牌家族）与
  `resource`（绑定的唯一资源）。refresh 另有 `rotated_at`，与 `revoked_at`
  分开记录。
- token 响应按 RFC 6749 §5.1：`access_token`、`token_type:"Bearer"`、
  `expires_in:3600`、`scope`，注册了 `refresh_token` 时才有 `refresh_token`，
  带 `Cache-Control: no-store`。

## 轮换与重用检测

- 每次首次换码创建一个独立令牌家族：家族 ID = 授权码行 ID，access 与 refresh
  都引用家族；家族隐式保存绑定的授权 ID、客户端与资源（各令牌行上）。
- `grant_type=refresh_token`：先校验客户端、资源与存在性，再判断状态——
  `rotated_at` 非空说明令牌已被正常轮换；`revoked_at` 非空是被改密/撤销授权
  吊销；过期同理拒绝。请求 scope 不超出 grant（`invalid_scope`；write 隐含
  read），用户 `token_version` 未变（改密即拒，双保险覆盖吊销扫描窗口）。
- 正常刷新在同一事务内校验客户端行仍存在且仍注册 `refresh_token`（与换码
  路径对称；能力被收回后旧 refresh 立即失效），再条件标记旧行已轮换
  （`rotated_at IS NULL AND revoked_at IS NULL` 才置位）+ 创建后继，并发下
  只有一次成功。锁竞争（含 WAL 的 `SQLITE_BUSY_SNAPSHOT`）整体重试事务，
  保证「重用先提交家族撤销」不会被写快照冲突回滚。
- **重用处置**：已验证客户端/资源对已轮换令牌的再次提交（含并发抢先），在
  同一事务内撤销该家族及其活跃 access/refresh，**先提交撤销再回 `invalid_grant`**
  （不因返回错误回滚撤销）。授权码重放同理撤销该码的家族。同一授权下其他
  家族不受影响；不扩散到其他会话。
- 刷新请求的 `scope` 先按同一套语法规则校验/归一，**只决定新 access 的权限**：新 refresh 保留旧 refresh 的
  grant scope（省略沿用），显式超出 grant 时 `invalid_scope`。发一个窄 access
  不撤销旧 access，也不永久改变 grant；永久缩权通过重新同意或撤销完成。

## 访问令牌校验（资源服务器）

`OAuthService.ValidateAccessToken(ctx, rawToken)`：哈希命中（行查询已过滤
revoked/expired，家族撤销也落在 revoked_at）→ `AuthService.IsTokenVersionCurrent`
通过。返回 `{user_id, client_id, authorization_id, family_id, resource, scopes,
token_version, expires_at}`。`/mcp` 中间件除上述校验外还要求
`resource == issuer + /mcp`，再进入 scope 级鉴权（write 隐含 read）。

## 失效模型

- **改密联动**：`AuthService.UpdatePassword` → `UpdatePasswordAndRotateSessions`
  的同一事务内（经 `SetOAuthService` 注入的钩子，闭包只用 tx）吊销该用户全部
  OAuth 授权、access 与 refresh 令牌。access 的版本自增机制本身已使快照比对
  失效，refresh 靠显式吊销 + 轮换时的版本比对双保险。未注入 OAuthService 时
  改密不触碰 OAuth 表（既有测试与构造路径不受影响）。
- **吊销授权**：`DELETE /api/oauth/authorizations/:id`（仅本人）：同一事务置
  授权 `revoked_at`、吊销该 `authorization_id` 下全部令牌，并作废未消费授权码
   （否则同 scope 重授权清掉 `revoked_at` 后旧码会复活）；即时生效，清单只
  显示未吊销授权。改密联动同样作废该用户全部未消费授权码。
- **授权码重放 / 刷新令牌重用**：撤销对应令牌家族并先提交撤销，再回
  `invalid_grant`（见「轮换与重用检测」）。
- **家族撤销**：家族内全部活跃 access/refresh 置 `revoked_at`；访问校验随之
  失败。其他家族与授权级凭证不受影响。
- 明文令牌/授权码不落日志：日志只记 client_id、user_id、authorization_id 等
  元信息。

## 响应格式约定

- 协议端点（`/oauth/register`、`/oauth/token`、`/.well-known/*`）按 RFC 原生
  格式返回，**不套** Fast Ship envelope，也**不进** openapi.yaml。
- 管理 API（`/api/oauth/authorize` GET/POST、`/api/oauth/authorizations`
  GET/DELETE-by-id）按 Fast Ship envelope，进 openapi.yaml（仅 JWT）；授权
  预取/提交只接受协议入口签发的签名上下文。

## 一次性迁移（INT-245 C）

启动迁移 `migrateOAuthTokenFamilies` 在 AutoMigrate 之后执行一次、可重复执行：

- 保留 DCR 注册与用户授权清单，旧注册回填 `response_types` / `grant_types`。
- 旧实现签发的、无法可靠回填家族与资源的 OAuth 授权码置 `used_at`、access /
  refresh 置 `revoked_at`：升级后 MCP 用户需重新授权一次（启动日志会打出
  警告与计数）。
- 新旧状态可区分：新实现的行一定带 `family_id`（access/refresh）或 `resource`
  （授权码），旧行为空串——不把未迁移的旧令牌当新链。
- Web JWT、REST API Key 与其他令牌族不受影响。旧 refresh 被吊销时
  `rotated_at` 保持 NULL，与「已轮换」区分。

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
  Bearer resource_metadata="{issuer}/.well-known/oauth-protected-resource"`，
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
  resource_metadata="{issuer}/.well-known/oauth-protected-resource"`。

挑战里的 `scope` 是「本令牌中用户仍可访问的项目 scope」与「本次所需
scope」的并集：同项目 write 覆盖 read，去重排序（`buildMCPChallengeScope`）；
用户已无权访问的项目不进挑战。挑战只在确认用户对目标项目有访问权之后
给出；项目级工具（list/create）对不属于用户或不存在的项目仍走不泄露归属
的「项目不存在」，issue 级工具则一律「问题不存在」（INT-247 经
轻量归属解析 `ResolveIssueProjectAccess` 判定，不存在与存在但无权同一文案，
错误差异探测不出某个 issue UUID 是否存在）。

普通参数、业务与服务错误保持 SDK 语义（200 + `result.isError`）；无效令牌
仍是 401 `invalid_token`。适配器只限定单条 `tools/call` 的 JSON 响应，
不按文案猜错、不重编业务请求、不缓冲 SSE。

### 授权页与登录页的响应头

`/oauth/consent` 与 `/login` 的 HTML（授权错误状态也是同一份 SPA HTML）加
`Content-Security-Policy: frame-ancestors 'none'` 与 `X-Frame-Options: DENY`；
`/oauth/consent` 与带 `?next=/oauth/consent…` 的登录页额外
`Cache-Control: no-store`（`/api/oauth/authorize` 的预取与提交响应同样
`no-store`，提交结果里带着授权码回跳地址）。其余站内页面（`/`、`/dashboard`
等）的响应头不变（`router/web.go` 的 `applyAuthPageHeaders`）。

两个实现细节：

- 路径判定不区分大小写：前端路由按大小写不敏感匹配，`/OAuth/Consent`
  同样会渲染授权页，必须拿到同一套头。
- 我们这条 CSP 以**独立的一条策略追加**（多条 CSP 头同时生效），不拼接进
  已有策略：段式拼接里已有的 `frame-ancestors 'self'` 会长期赢过追加的
  `'none'`。

### 工具（`fastship_` 前缀）

命名选 `fastship_`：工具名字符集（字母/数字/`_-.`）允许下划线，与模块语义
同源可读。INT-247 起增补五个接单闭环工具与 get_issue 详情附加投影，使
Agent 只靠 OAuth MCP（不装 skills/fast-ship 技能、不用 `fsk_` API Key、
不写本地 config）就能走完「读需求 → 开工 → 写共识 → 关联 PR → 同步 PR
→ 写总结 → 置 done」的闭环。

| 工具 | 作用 | scope |
| --- | --- | --- |
| `fastship_list_issues` | 按 project 列 issue（state/q/label 过滤 + 分页），条目保持精简投影 | `project:<id>:read` |
| `fastship_get_issue` | Issue 详情；另附 `collab`（协作区，形状同 REST 详情）与 `pull_requests`（已关联 PR，无关联为 `[]`） | `project:<id>:read` |
| `fastship_create_issue` | 创建 internal issue（title/body/workflow_status） | `project:<id>:write` |
| `fastship_update_issue` | 更新标题/正文/标签（缺省字段不修改） | `project:<id>:write` |
| `fastship_close_issue` | 关闭（reason 可选 completed/not_planned） | `project:<id>:write` |
| `fastship_reopen_issue` | 重开 | `project:<id>:write` |
| `fastship_add_comment` | 发 issue 评论 | `project:<id>:write` |
| `fastship_list_comments` | 列 issue 评论（分页；page_size 缺省 50、上限 100），条目形状同 REST | `project:<id>:read` |
| `fastship_set_workflow_status` | 置站内工作流状态 todo/in_progress/done（不改 open/closed、不同步上游；刷新 issue 的 `updated_at`，置 in_progress/done 移除推荐记录） | `project:<id>:write` |
| `fastship_set_collab_document` | 写协作区共识/总结（kind=consensus/summary，作者记为 agent） | `project:<id>:write` |
| `fastship_attach_pull_request` | 按 PR URL 关联 PR（幂等；上游失败不落行） | `project:<id>:write` |
| `fastship_sync_pull_requests` | 从远端 forge 刷新已关联 PR 快照（原样返回 items/failures） | `project:<id>:write` |

- scope 判定：项目 id 从工具入参（list/create）或 issue 归属（其余，经
  轻量归属解析 `ResolveIssueProjectAccess`，只查 issue 行与项目行，不加载
  详情）解析；write 隐含 read。判定顺序是 **先归属、后 scope**：issue 级
  工具对不属于当前用户或不存在的 issue 一律「问题不存在」（不泄露归属，
  也不给挑战）；只有确认访问权后才可能判定 scope 不足——自己有权限但
  scope 未覆盖该项目仍是真正的 403 `insufficient_scope`。需要完整详情的
  工具（get_issue）在归属与 scope 通过**之后**才调 `IssueService.Get`。
- 全部以授权用户身份走 IssueService（与 JWT 同一条链），不走 API Key 路径。
- get_issue 的附加投影（INT-247）：在精简投影的既有键上不变地增补
  `collab`（`consensus`/`summary` 两个指针）与 `pull_requests`。两者都在
  确认归属与 read scope **之后**才查；读取口径分两种（INT-247）：
  **读取成功**时键一定存在——无文档则 `collab` 为
  `{"consensus":null,"summary":null}`、无关联则 `pull_requests` 为 `[]`（非
  null）；**读取失败**时该键整体缺省（不是 null、不是空对象/空数组），服务
  端每次降级记一条 warn 日志。即「键缺失 = 读取失败（可重试），键存在且为
  空 = 确实没有（不要写回/覆盖用户清空的内容）」——与 REST 详情用
  `omitempty` 省略失败字段的口径一致。**list_issues 不带这两键**，列表保持
  精简。
- set_workflow_status（INT-247）：只接受 todo/in_progress/done（其余含空串
  按参数无效拒绝，不进服务层）；复用 `UpdateInternalMeta(…, "MCP")`，只改
  站内 internal meta 的工作流列：不改 open/closed、不设 state_reason、不同步
  上游，但会刷新 issue 的 `updated_at`（看板排序跟随变动），置
  in_progress/done 还会移除该 issue 的推荐记录。返回持久化后的
  `workflow_status`，不回显入参。先做入参校验再 resolveIssue：非法值不产生
  scope 挑战、也不查库。
- set_collab_document（INT-247）：kind 仅接受 consensus/summary，作者种类
  固定 agent，用户身份取本请求 OAuth 用户；非空与长度约束由协作区服务层
  判定。**只覆盖指定块，不提供删除工具**；consensus 与 summary 互不覆盖。
- attach_pull_request（INT-247）：先 resolveIssue（归属 + write scope）再
  触达上游/forge；同一 PR 重复关联幂等（返回既有行），上游拉取失败不落
  关联行——均由服务层保证，MCP 层只传参与映射错误。
- sync_pull_requests（INT-247）：会写库；复用
  `SyncIssuePullRequests(ctx, …)`，原样返回 `{items, failures}`，不因
  failures 非空整体报错。无关联时 items/failures 均为空数组。
- 这五个工具让 Agent 不依赖 skills/fast-ship 技能与 API Key 走完接单闭环
  （INT-247 第一阶段）；旧入口第一/第二阶段并存，技能退役见 INT-247
  第二阶段。
- **硬边界**：不登记进站内机器人动作注册表（INT-195/INT-202），不接入
  机器人工具循环（INT-101），不碰 `bot_*` 文件。

### 已知限制

- 工具调用的 ctx 不保证随 POST 断连取消（SDK 无状态模式）；
  `sync_pull_requests` 的 30s 是分阶段内部预算（每阶段读库/拉取各自限时），
  不是整个工具调用的上限。
- 令牌清理：`oauth_access_tokens`/`oauth_refresh_tokens` 吊销与过期行、
  `oauth_authorization_codes` 已用行尚无后台清扫（对齐
  `refreshTokenRepo.CleanExpired` 的做法，待后续任务）。
- 无状态模式不支持 server→client 请求（sampling/roots/elicitation）与独立
  SSE 流；现有工具均为请求-响应型，不受影响。
- `fastship_list_issues` 的关键词搜索依赖 FTS 表，生产可用；无状态会话不
  保留游标，深翻页按 page/page_size 逐页拉。

## 后续候选（未排期）

- 令牌清理：`oauth_authorization_codes` 过期/已用行与吊销令行的后台清扫
  （对齐 `refreshTokenRepo.CleanExpired` 的做法）。
