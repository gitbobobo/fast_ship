# OAuth 2.1 授权服务与 MCP 资源（INT-222）

Fast Ship 作为 OAuth 2.1 授权服务器，保护 MCP 资源 `{PublicURL}/mcp`。本篇记录
授权服务核心（数据模型、令牌族、发现端点、失效模型）、`/mcp` 协议端点与 Web
授权面。

实现分布：`server/internal/model/oauth.go`、`server/internal/repository/oauth.go`、
`server/internal/service/oauth.go` 与 `oauth_refresh.go`（刷新轮换与取消语义）、
`server/internal/handler/oauth.go`（含 `/mcp`
端点与工具宿主 `service/mcp.go`、鉴权中间件 `middleware/mcp_auth.go`）。路由装配在
`router.Setup`（协议端点挂根路径）与 `cmd/server/main.go`。浏览器授权页是 SPA
路由 `web/src/routes/oauth/authorize.tsx`（页面挂在 `/oauth/consent`；未登录经
`?next=` 回跳，登录后选择
项目与读写档）；设置页「已授权的应用」在 `web/src/routes/settings/oauth-apps.tsx`，
授权范围按项目标签流式排布（项目名超长时在标签内换行，不截断），超过 6 个折叠成「+N 展开」
并可展开/收起，不再把全部项目名拼成一整段长文本；权限档是独立的浅底徽标，应用名
下方附项目总数用于区分同一客户端的多次授权。窄屏下表格横向滚动，操作列贴右缘，
吊销按钮始终可见。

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
   页面只消费签名上下文，不再自行拼装回调/PKCE/state。项目多选按两列网格
   排列（窄屏保持单列），标题行提供「全选／全不选」双向切换按钮：全选后按钮
   文案变为全不选，与逐个勾选共享同一份 `selectedIds`；`scope_locked` 时不渲染
   项目选择区。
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
  `expires_in:3600`、`scope`，注册了 `refresh_token` 时才有 `refresh_token`；
  成功与错误响应都带 `Cache-Control: no-store` + `Pragma: no-cache`（在
  `Token` 入口统一设置）。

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
  只有一次成功。锁竞争（含 WAL 的 `SQLITE_BUSY_SNAPSHOT`）整体重试事务
  （`TransactionWithRetryContext`：每次尝试前查 `ctx.Err()`、退避随 ctx
  提前退出，见下节），保证「重用先提交家族撤销」不会被写快照冲突回滚。
- **重用处置**：已验证客户端/资源对已轮换令牌的再次提交（含并发抢先），在
  同一事务内撤销该家族及其活跃 access/refresh，**先提交撤销再回 `invalid_grant`**
  （不因返回错误回滚撤销）。授权码重放同理撤销该码的家族。同一授权下其他
  家族不受影响；不扩散到其他会话。
- 刷新请求的 `scope` 先按同一套语法规则校验/归一，**只决定新 access 的权限**：新 refresh 保留旧 refresh 的
  grant scope（省略沿用），显式超出 grant 时 `invalid_scope`。发一个窄 access
  不撤销旧 access，也不永久改变 grant；永久缩权通过重新同意或撤销完成。

## 刷新预算与取消语义（INT-251）

生产事故：单连接池下刷新请求在等待数据库连接期间客户端已超时断开，连接释放
后服务端仍把刷新令牌轮换并提交；客户端没收到新令牌，拿旧令牌重试被判为
「重用」→ 整个令牌家族被撤销。refresh_token 路径按下面的口径防再发：

- **服务端预算 10 秒**：从请求进入 `Token` handler 开始计时，
  `grant_type=refresh_token` 分支在表单解析之后从请求 ctx 派生 `入口 + 10s`
  的子 ctx（`context.WithDeadline`，父级更早截止自然优先）——即表单解析
  耗时计入这 10 秒；严格 issuer 读取与事务重试共享这份派生 ctx，不逐次
  重置。MCP 客户端刷新预算为 15 秒，服务端预算必须短于它，保证超时责任
  在服务端、客户端还能收到语义明确的错误体。
- **取消/超时不得事后提交轮换**：进入 service 先查 `ctx.Err()`；事务每次尝试前
  （repository 层）与每处写操作前再查——等待连接与事务回调执行期间观察到取消
  即退出或整笔回滚，旧令牌 `rotated_at` 保持 NULL、无新行，同一令牌稍后重试
  仍有效。已进入提交阶段后取消不再中断提交（`database/sql` 只在开始提交前
  检查 ctx，SQLite 驱动的 commit 走 `context.Background()`），这一窗口的竞态
  不可消除：提交成功后按成功返回令牌。
- **单连接池约束**：等待连接期间取消必须随 ctx 退出（池级借连接等待本来没有
  超时，规则见 docs/internal/database.md），issuer 读取在事务外完成——事务
  闭包内禁止再向池根借连接（INT-97）。父请求本身已取消/到期时 handler 不写
  任何响应并中止链路：Gin 会在链路末尾补一个空 200，但此时客户端连接已
  断开，写不出有效响应，该补发无实际意义。
- **严格配置读取**：刷新路径的 issuer 用 `IssuerStrict` →
  `PublicURLStrict`——只读数据库行，仅 `ErrRecordNotFound` 或值为空时才回落
  `cfg.Server.PublicURL`，其他读错误原样上抛，不吞成空串继续跑。
- **错误到响应的映射**（只在 `grant_type=refresh_token` 分支）：
  - 预算耗尽、严格配置读失败、锁重试耗尽 → HTTP 503
    `{"error":"temporarily_unavailable","error_description":"Please retry later."}`
    （业务码 41204）：底层原因只保留在错误链里、不进入协议响应；暂时不可用
    日志只记阶段、耗时、错误类别。客户端应带**同一令牌**稍后重试，
    **不得据此认定授权失效**——这正是与 `invalid_grant` 的分界。
  - issuer 配置错误（`ErrPublicURLMissing`/`ErrOAuthIssuerInvalid`）照旧 503
    `temporarily_unavailable`。
  - 令牌/客户端/用户查询只把 `ErrRecordNotFound` 当「不存在」处理；其他
    数据库错误与任何识别不出的错误一律 500 `server_error`——**技术错误绝不
    伪装成 `invalid_grant`**（它会让客户端重授权并触发家族撤销）。
- 日志只记阶段、耗时、错误类别（`stage`/`elapsed`/`error_kind`），不记令牌、
  表单与响应体。
- **范围边界（已知缺口）**：上述不变量本轮只落在 `refresh_token` 分支。
  `authorization_code` 换码分支仍是宽容 issuer 读取、事务不受取消预算约束，
  授权码/授权/用户查询的数据库错误仍折成 `invalid_grant`。但 handler 的兜底
  从 400 `invalid_grant` 改成 500 `server_error` 对**所有 grant_type** 生效：
  换码分支里未被识别的错误（客户端查询、消费授权码、签发、事务提交失败等）
  现在回 500 而不是 `invalid_grant`。后续任务补齐前不要按全站生效理解。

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
- 请求体有两道封顶，缺一不可。**第一道在 peek 之前**：`peekJSONBatchArray`
  为判批处理要对前导空白逐字节 `Discard`，这段发生在 SDK 的
  `MaxRequestBodyBytes` 生效之前——不先封顶，chunked 请求发一堆空白就能把
  上限绕过去（实测 32 MiB 空白被整段读走、状态码 200）。**第二道交给 SDK**：
  给 `StreamableHTTPOptions.MaxRequestBodyBytes` 传换算值（`(n+2)/3*4` +
  1 MiB JSON 余量，base64 膨胀按精确长度算），由 SDK 对带 `Content-Length`、
  chunked 与 HTTP/2 的解码读取统一回 413。**这个字段不能留空**：SDK 默认值
  是 4 MiB，留空会让 3 MiB 以上的原图在上传时被提前拒掉，与「大小受服务端
  upload 上限约束」的承诺矛盾。声明了长度的超限请求另在入口快速拒绝。
  未配置上传上限（0）时两道都不限制（SDK 传 -1），与 REST 同口径。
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
同源可读。**共 26 个，按读/写分两组**：INT-247 第一阶段落 12 个（读需求 →
开工 → 写共识 → 关联/同步 PR → 写总结 → 置 done 的接单闭环），第二阶段
补 14 个（项目与标签发现、截图与标注、附件上传与下载、正文图片、checklist、
推荐、解绑 PR），使 Agent 只靠 OAuth MCP（不用 `fsk_` API Key、不写本地
config、不依赖仓库外技能）就能覆盖日常接单与交付动作。

工具描述是 agent 的唯一说明书：入参、越界行为、幂等性、副作用都写在
`jsonschema` 描述里，站外不再维护副本（`docs/api.md` 是 REST 消费方视角，
两者不互相抄写）。

#### 读工具

| 工具 | 入参 | 作用 | scope |
| --- | --- | --- | --- |
| `fastship_list_projects` | `include_shelved`（布尔，缺省 false，只列未搁置） | 列本请求用户令牌 scope 覆盖的项目（read 或 write 均算），`access` 回报最高档；**不需要项目 scope** 即可调用 | 无（不要求项目 scope） |
| `fastship_list_issues` | `project_id`、`state`、`q`、`label`、`page`、`page_size` | 按 project 列 issue，条目保持精简投影 | `project:<id>:read` |
| `fastship_get_issue` | `issue_id` | Issue 详情；另附 `collab`、`pull_requests`（第一阶段）与 `checklist`、`attachments`（第二阶段，见下） | `project:<id>:read` |
| `fastship_list_comments` | `issue_id`、`page`、`page_size` | 列 issue 评论（page_size 缺省 50、上限 100），条目形状同 REST | `project:<id>:read` |
| `fastship_list_labels` | `project_id` | 标签与可选值：`labels`（name/color/description）、`assignees`、`milestones`、`source` | `project:<id>:read` |
| `fastship_list_screenshot_annotations` | `project_id`、`status?`、`outdated?`、`issue_id?`、`screen_id?`、`platform?`、`locale?`、`theme?` | 列项目截图标注，`items` 与 REST `GET /api/projects/{id}/screenshot-annotations` 的 data.items 同形；`platform`/`locale`/`theme` 是逗号多值字符串，`__none__` 表示未标注桶（与 REST query 共用同一套解析） | `project:<id>:read` |
| `fastship_get_annotation_image` | `annotation_id`、`variant?`（`crop` 缺省 / `full`） | 返回「标注摘要 JSON + 图片」两个内容块：`crop` 是服务端裁切后的 PNG，`full` 是所属截图原图（> 8 MiB 只允许 crop） | `project:<id>:read`（先 annotation → 项目再判） |
| `fastship_get_screenshot_image` | `screen_id` | 返回「截图元数据 JSON + 原图」两个内容块；原图 > 8 MiB 报错 | `project:<id>:read`（先 screen → 项目再判） |
| `fastship_download_issue_attachment` | `attachment_id` | 读附件内容：文本类直接给原文，图片给 `ImageContent`，其余给 base64 段；> 10 MiB 拒绝并指向 `download_url` 走 REST | `project:<id>:read`（先 attachment → issue → 项目再判） |

#### 写工具

| 工具 | 入参 | 作用与副作用 | scope |
| --- | --- | --- | --- |
| `fastship_create_issue` | `project_id`、`title`、`body?`、`workflow_status?` | 创建 internal issue | `project:<id>:write` |
| `fastship_update_issue` | `issue_id`、`title?`、`body?`、`labels?` | 更新标题/正文/标签，缺省字段不修改（`labels` 整体替换） | `project:<id>:write` |
| `fastship_add_comment` | `issue_id`、`body` | **GitHub 来源的 issue 只落一条待审草稿（不会发到 GitHub）**，返回 `{status:"pending_approval", published:false, draft_id, issue_id, review_url, expires_at, actor_login}`；internal issue 直接落本地评论。见「GitHub 评论草稿与人工确认（INT-252）」 | `project:<id>:write` |
| `fastship_set_workflow_status` | `issue_id`、`workflow_status` | 置 todo/in_progress/done；只改站内工作流列，不改 open/closed、不同步上游，但刷新 `updated_at`；置 in_progress/done 会移除推荐记录 | `project:<id>:write` |
| `fastship_close_issue` | `issue_id`、`reason?`（completed/not_planned，缺省 completed） | 关闭；只在用户明确要求时关闭 | `project:<id>:write` |
| `fastship_reopen_issue` | `issue_id` | 重开 | `project:<id>:write` |
| `fastship_set_collab_document` | `issue_id`、`kind`（consensus/summary）、`body` | 写协作区；只覆盖指定块、不提供删除，作者固定 agent | `project:<id>:write` |
| `fastship_attach_pull_request` | `issue_id`、`url` | 按 PR URL 关联（幂等；上游失败不落行） | `project:<id>:write` |
| `fastship_sync_pull_requests` | `issue_id` | 从远端 forge 刷新已关联 PR 快照（原样返回 items/failures） | `project:<id>:write` |
| `fastship_upload_screenshot` | `project_id`、`screen_key`、`content_base64`、`file_name?`、`title?`、`platform?`、`locale?`、`theme?` | 上传/覆盖界面截图；三个维度字段是三态（缺省=继承同 key 既有截图、`""`=清为未标注、有值=设置）；同 (screen_key, platform, locale, theme) 覆盖，覆盖会把该截图上的 open 标注置 outdated；返回 `ScreenshotUploadResult` | `project:<id>:write` |
| `fastship_resolve_screenshot_annotation` | `annotation_id` | 只把标注置 `resolved`；不做批量、不改文字与关联 | `project:<id>:write` |
| `fastship_upload_issue_attachment` | `issue_id`、`file_name`、`content_base64` | 上传 issue 文件附件（上传者记 `MCP`）；GitHub 来源 issue 只读，返回现有「问题只读」错误 | `project:<id>:write` |
| `fastship_upload_issue_image` | `issue_id`、`file_name`、`content_base64` | 上传内部 issue 图片资源，返回 `content_url` 与 `markdown`，把 markdown 写进正文即完成挂载 | `project:<id>:write` |
| `fastship_replace_checklist` | `issue_id`、`items[{id?, title, is_completed?}]` | **整组替换**：没带上的旧条目会被删除，`items=[]` 清空清单并重置进度；返回 `IssueInternalMeta` | `project:<id>:write` |
| `fastship_set_recommendation` | `issue_id`、`reason`、`priority?`、`dependencies?` | 覆盖 upsert 推荐；`priority` 只接受 model 枚举值；目标须 open 且工作流未设置/todo（否则 40910），已被用户延后的不可写入（40911） | `project:<id>:write` |
| `fastship_delete_recommendation` | `issue_id` | 删除推荐；被用户延后的返回 40911 | `project:<id>:write` |
| `fastship_detach_pull_request` | `issue_id`、`link_id` | 解绑已关联 PR；关联不存在 40412 | `project:<id>:write` |

- scope 判定：项目 id 从工具入参（list/create/upload_screenshot）或资源归属
  （issue、标注、截图、附件；经轻量归属解析，只查归属链上的行，不加载详情、
  不读文件、不解码图片、不查上游）解析；write 隐含 read。判定顺序是
  **先归属、后 scope**：issue 级工具对不属于当前用户或不存在的 issue 一律
  「问题不存在」，标注/界面/附件级同理（「截图标注不存在」「界面不存在」
  「问题附件不存在」，不泄露归属，也不给挑战）；只有确认访问权后才可能判定
  scope 不足——自己有权限但 scope 未覆盖该项目仍是真正的 403
  `insufficient_scope`。需要完整详情的工具（get_issue）在归属与 scope 通过
  **之后**才调 `IssueService.Get`。归属解析：`ResolveIssueProjectAccess`、
  `ResolveAnnotationProjectAccess`、`ResolveScreenProjectAccess`、
  `ResolveAttachmentProjectAccess`。
- 全部以授权用户身份走各业务服务（IssueService、协作区、截图/标注、附件、
  推荐；与 JWT 同一条链），不走 API Key 路径；平台层（机器人、REST handler）
  的字段级拒绝不抄进 MCP，MCP 层只强制归属与 scope。
- get_issue 的附加投影（INT-247）：在精简投影的既有键上不变地增补
  `collab`（`consensus`/`summary` 两个指针）与 `pull_requests`。两者都在
  确认归属与 read scope **之后**才查；读取口径分两种（INT-247）：
  **读取成功**时键一定存在——无文档则 `collab` 为
  `{"consensus":null,"summary":null}`、无关联则 `pull_requests` 为 `[]`（非
  null）；**读取失败**时该键整体缺省（不是 null、不是空对象/空数组），服务
  端每次降级记一条 warn 日志。即「键缺失 = 读取失败（可重试），键存在且为
  空 = 确实没有（不要写回/覆盖用户清空的内容）」——与 REST 详情用
  `omitempty` 省略失败字段的口径一致。**list_issues 不带这两键**，列表保持
  精简。第二阶段再补 `checklist`（`[{id,title,is_completed}]`，来自
  `InternalMeta.Checklist`）与 `attachments`（`[{id,file_name,file_size,
  mime_type,download_url,uploader,created_at}]`，来自 `resp.Attachments`）：
  两者键**恒存在**，无内容时为空数组（与 `collab`/`pull_requests` 的读取
  失败口径不同：它们来自已经取到的详情响应，没有第二次读取可失败）。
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
- list_projects（INT-247）：单独一条豁免——它不需要项目 scope（否则就无法
  知道自己被授权了哪些项目）。只返回令牌 scope 覆盖的项目，`access` 反映
  最高档；`include_shelved=true` 才把搁置项目也列出来。
- list_labels（INT-247）：项目配了 GitHub 仓库（owner+repo 非空）时先取仓库
  标签；未配仓库、仓库没有标签或获取失败时回退项目过滤选项，此时
  `source="project"`、`labels` 只有 name（color/description 为空串）。
  「未配仓库」与「仓库为空」是正常状态，静默回退；只有真的读失败才记一条
  warn（不带凭证）——否则未接 GitHub 的项目每次调用都刷告警，掩盖真问题。
  `assignees`/`milestones` 恒来自项目过滤选项。
- 截图/标注三件（INT-247）：`get_annotation_image` 与
  `get_screenshot_image` 返回「文本 + 图片」两个内容块，图片按 MCP 规范是
  base64 编码的字节。**两个变体共用 8 MiB 闸**（`mcpReadCappedBytes`，读
  cap+1 字节判超限）：full 超限提示改用 `crop`；crop 也超限（标注框占了整屏）
  时提示到界面上查看——工具描述把 crop 当作大图的替代方案，它本身不能没有
  上限。两者都先解析归属再取图，不要为了一次 403 去读文件或解码。
- upload_screenshot（INT-247）：`content_base64` 是标准 base64，**流式**解码
  （不先全量载入内存），非法 base64 归为参数无效（40001）而不是「服务器
  内部错误」；文件大小受服务端 upload 上限约束。`platform`/`locale`/`theme`
  是三态：字段缺省（JSON 里不出现）继承同 `screen_key` 既有截图、`""` 清除
  为未标注、有值则设置。覆盖会把该截图上的 open 标注置 outdated——这是工具
  描述里必须写明的副作用。
- resolve_screenshot_annotation（INT-247）：只置 `status=resolved`，不做批量、
  不改文字与关联。
- 附件与图片（INT-247）：上传类入参先做一遍 base64 语法预校验（字母表/长度/
  padding，失败即 40001），通过后把流式解码器交给服务层，服务层自己的
  `io.LimitReader(max_file_size+1)` + 流式落盘负责范围与落盘——工具层不把
  内容整体读进内存。上传者记 `MCP`。attachment 是文件附件，image 是正文内
  图片（返回 `content_url` 与 `markdown`）。GitHub 来源 issue 只读，返回现有
  「问题只读」（40908）。
- download_issue_attachment（INT-247）：干净客户端不该为了读一个附件回退到
  REST + `fsk_`，所以 MCP 也提供下载：文本类直接给原文（日志、JSON、patch），
  图片给 `ImageContent`，其余给 base64 段；超过 10 MiB 拒绝并提示用
  `get_issue` 里附件的 `download_url` 走 REST——单个 JSON-RPC 响应塞大文件
  不是它该干的事。**文本分支要求字节是合法 UTF-8**：Go 的内容嗅探对 GBK、
  UTF-16 同样返回 `text/*`，直接当字符串写出会被 `json.Marshal` 默默替换成
  U+FFFD，客户端只拿到乱码；这类附件退回 base64 段，并在文件头的
  `encoding_note` 里说明原因。
- replace_checklist（INT-247）：**整组替换**，没带上的旧条目会被删除，
  `items=[]` 清空清单并把进度重置；工具描述必须把这条写在描述里，否则模型
  会把它当成增量更新。
- 推荐两件（INT-247）：`set_recommendation` 是覆盖 upsert，`priority` 只接受
  model 枚举值（非法值 40001）；目标须 open 且工作流未设置/todo（40910），
  已被用户延后的推荐不可写（40911）、只有未被延后的可删。
- detach_pull_request（INT-247）：只删关联行，关联不存在 40412；不触达 forge。
- 这 26 个工具让 Agent 只靠 OAuth MCP 就能走完接单闭环与日常交付；
  仓库不再分发 `fast-ship` 技能（INT-247 第二阶段），旧用户迁移见本文
  「从 fast-ship 技能迁移」一节。
- **硬边界**：不登记进站内机器人动作注册表（INT-195/INT-202），不接入
  机器人工具循环（INT-101），不碰 `bot_*` 文件。

### GitHub 评论草稿与人工确认（INT-252）

MCP 对 **GitHub 来源**的 issue 只能提请，不能写入：`fastship_add_comment` 落一条
`issue_comment_drafts` 草稿（24h 有效），不调 GitHub、不写评论镜像、不推进已读
水位、不覆盖协作区。返回体里没有评论 `id`，只有 `draft_id` 与 `review_url`
（`{public_url}/projects/{pid}/issues/{iid}?commentDraft={did}`）——工具描述明确
要求 Agent 只把链接交给用户，不得声称已发表。internal issue 行为不变（直接落
本地评论）。

**只有 Web JWT 所有者能确认**：`GET /api/issues/{iid}/comment-drafts` 与
`POST …/{did}/reject|publish|archive` 走与 `POST /issues/{iid}/comments` 同一条
`RequireJWT` 链；MCP/OAuth 令牌、`fsk_` API Key 一律进不来。Web 详情页在评论
输入框上方逐条展示草稿（目标仓库/编号、发送账号、剩余时间、只读正文），点
「发布到 GitHub」弹二次确认框（默认焦点在取消），**无批量批准、无自动重试**；
发布请求失败时弹窗不关闭，切到「发布结果待核对」态，主操作改为「到 GitHub
核对」并提供「刷新状态」重新拉取草稿，不在原处保留「确认发布」按钮。

状态机（`server/internal/model/issue_comment_draft.go`）：

- `pending` → `rejected`（拒绝）/ `invalidated`（发布前复核失败）；
- `pending` → `sending`：发布前重新核实仓库数字 ID、发送账号、Issue 编号与
  远端 ID、正文 SHA-256、项目归属；随后用**条件更新**（`WHERE status='pending'
  AND expires_at > now`）抢占成 `sending`，恰好命中一行者才调 GitHub——
  并发双击 / 重放 / 拒绝竞态都只可能有一次远端写入。`now` 在两次远端只读复核
  之后重新取，复核期间刚好到期的草稿不会被抢占（返 40938）；
- `sending` → `published`（先落远端 ID/URL，再写镜像；镜像失败只标
  `mirror_pending`，仍算已发布，绝不重发）/ `failed`（4xx 等明确未创建，可
  重新提请）/ `unknown`（超时、断连、5xx 或超过 2 分钟未落终态的 `sending` 读取时
  收口）。`unknown` 不提供重试，须人工到 GitHub 核对后在 Web 点「已核对，归档」
  （`archive` 只接受 `unknown`）；同内容还有 `sending` 或未归档 `unknown` 时
  拒绝再次提请（40937），避免发送窗口里多出一条 pending 重发成两条相同评论。
  超过 2 分钟的 `sending` 会在列表读取或新提请前先收口为 `unknown`（`stale_sending`），
  不会以「发送中」状态永久挂在拦重里。

同用户 + 同目标 + 同账号 + 同正文的**有效 pending** 提交去重：复用原草稿，
不延长 TTL（先锁 Issue 行再查重）。已过期的 `pending` 不算未决：既不能发布也
不能拒绝，列表只按 7 天窗口当历史记录列出（未过期 pending / sending / unknown
恒包含），前端也不把它计入发布确认数；同样不计入的还有只有进度展示、
没有操作按钮的 `sending`。列表里仅剩 `unknown` 时，标题改为「待核对的 GitHub
评论」并提示先到 GitHub 核对再归档。错误码：40438 不存在（跨用户/错配
iid 同一文案）、40936 状态已变化、40937 同内容发送中或结果不明未归档、40938
已过期、40939 快照失效。草稿不存 token：发送时用项目当时配置的凭据现取；若
期间换绑仓库或换发送账号，发布前复核会把它置 `invalidated`，而不是按新目标重发。

### 保留在 REST、不进 MCP 的能力

有三组能力**故意不登记成 MCP 工具**，只能带 `fsk_` API Key（或 JWT）走 REST：

| 能力 | 端点 | 为什么留在 REST |
| --- | --- | --- |
| T3 环境发现与项目绑定 | `GET /api/environments/t3-projects`、`PUT`/`DELETE /api/projects/{id}/t3-bindings/{envId}` | 返回值含各环境的项目清单与环境身份，是环境/部署级信息（见 [t3-bindings.md](t3-bindings.md)） |
| 项目日志上传与查询 | `POST /api/projects/{id}/logs`、`GET /api/projects/{id}/logs` | 日志面是运行期凭证面：上传凭 API Key 命中项目归属，查询可按 run 聚合、整堆清理 |
| Fast Ship 自身日志 | `GET /api/self-logs`（含 `/aggregate`、`/trace`） | 部署诊断面，覆盖全站而非单个项目（见 [self-logs.md](self-logs.md)） |

原因只有一条：**这些是环境/部署级权限，不能借项目的 write scope 扩权**。OAuth
的 scope 只有 `project:<id>:read|write`，没有环境级或部署级档位；若把它们挂到
项目 write 上，任意一个拿到某项目写权限的被授权应用就能读其他环境的项目清单、
整仓日志或部署自身日志——那是把授权面的边界改掉了，不是加个工具。真要进 MCP，
得先有独立的 scope 档位与同意页上的展示，是另一件事（未排期）。

同理，MCP 不提供任何「代答凭证」「配对/删除环境」的能力；这类动作只能由用户在
Web 上完成。

### 从 fast-ship 技能迁移（INT-247 第二阶段）

INT-247 之前，Agent 的入口是仓库分发的 agent 技能（`skills/` 下的技能包：本地
REST 脚本 + 手写 API 说明）。第二阶段删掉了整个技能目录：不再分发，也不再在
任何界面或文档里提示安装。

- **Agent 入口只有一个**：站点自己的 `/mcp`（OAuth 授权，工具描述即说明书）。
- **公开 REST 与 `fsk_` API Key 不废弃**：CI、脚本、机器人、已有集成不受影响；
  REST 参考文档改由 `make api-docs` 生成到 `docs/api.md`（之前生成到技能目录）。
- 旧技能里的语义（字段级权限、multipart、checklist 整组替换、`q` 内存过滤、
  collab 只在详情）已逐条核对进 `server/api/openapi.yaml`，因此都出现在
  `docs/api.md` 里——删技能没有删掉任何「只写在技能里」的约束，核对记录见
  [api-contract-docs.md](api-contract-docs.md)。
- 旧用户本机可能还留着技能副本与 `~/.config/fast-ship/config.yaml`；**我们不
  代删**（那是用户自己的机器），README 里给出自行清理的建议。用 REST 也不需要
  那个配置文件，带 `Authorization: Bearer fsk_…` 即可。
- 已授权的 MCP 应用不需要重新授权：工具是新增的，scope 模型未变；新工具会在
  下次 `tools/list` 时出现。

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
