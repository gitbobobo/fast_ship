# API 契约文档

契约真相源是手写的单文件 `server/api/openapi.yaml`。Go 类型、Web 的 TypeScript 类型和 REST 参考文档（`docs/api.md`）都从它生成，字段表不再维护第二份。

## 真相源

`server/api/openapi.yaml` 覆盖 `server/internal/router/router.go` 注册的全部 `/api` 路由。组件 schema 用文件内 `$ref`，不拆成多个文件，也不引用外部文件。

## 生成链路

三条命令，输入都是这份 yaml。`make api-types` 一次跑完前两条。

`make api-types` 的 server 段用 oapi-codegen 写出 `server/internal/api/types.gen.go`。配置在 `server/api/oapi-codegen.yaml`，版本由 `server/go.mod` 的 `tool` 指令钉死（当前是 `github.com/oapi-codegen/oapi-codegen/v2 v2.8.0`）。生成文件提交进 git。`go test` 会再跑一次生成，并断言结果和已提交文件逐字节一致。

`make api-types` 的 web 段是 `pnpm --dir web api-types`，用 openapi-typescript 写出 `web/src/types/api.gen.ts`。版本是 `web/package.json` 的 devDependency，实际取值由 `web/pnpm-lock.yaml` 钉死。生成文件提交进 git；CI 的 `web-check` 作业重新生成一次并和已提交文件比对，不一致就让流水线失败。

`make api-docs` 运行 `server/cmd/apidocgen`（在 `server` 目录下 `go run ./cmd/apidocgen`），写出 `docs/api.md`。同一份 yaml 两次运行，markdown 逐字节相同；`go test ./cmd/apidocgen` 断言已提交文件与重新渲染结果一致（`server/cmd/apidocgen/main_test.go` 读 `../../../docs/api.md`）。文件头注明请勿手改。生成器会自己建 `docs/` 目录，但不建其他目录——输出路径只此一处（`outPath` 与 `os.MkdirAll`）。

直接调 codegen 的命令写在 `server/api/oapi-codegen.yaml` 顶部：`cd server && go tool oapi-codegen -config api/oapi-codegen.yaml api/openapi.yaml`；web 段单独跑用 `pnpm --dir web api-types`。

## 生成文档的边界

旧标题是「生成覆盖不到的部分」，列出的是必须靠 agent 技能手写、spec 表达不了的语义。
技能删除后重新逐条核对，发现这些全部已能在 spec 里表达，生成文档也能展开，因此本节
改为记录「这些语义现在归谁说」：

| 语义 | spec 里的真相源 | 生成文档里的样子 |
| --- | --- | --- |
| multipart 端点是表单上传，不是 JSON | 各端点的 `requestBody.content.multipart/form-data` + 字段表（如 `POST /api/issues/{iid}/attachments`、`POST /api/projects/{id}/screenshots`） | 「`multipart/form-data`，必填。表单字段，不是 JSON。」 |
| Issue 图片响应里的 `markdown` 要回填正文 | `POST /api/issues/{iid}/assets` 的 description 与 `IssueImageAsset.markdown` | 端点说明 + 字段表 |
| 字段级权限：API Key 不能改 `state` / `state_reason`、不能发评论、不能写 ship-hook | 文件头约定（「仅 JWT」= API Key 携带即 403/40301，写在各字段 description 中）+ `PUT /api/issues/{iid}` 的 `state` 字段说明 + 各端点 summary 的「仅 JWT」 | 端点 description 与字段说明 |
| collab / recommendation 的 PUT 与 `POST /api/projects/{id}/logs` 只接受 API Key | 对应端点 summary 里的「仅 API Key；JWT 返回 40303」 | 端点 summary 原样保留；但**鉴权行仍写 `JWT+API Key`**（spec 里两个 security 档都声明了，拒绝发生在 handler 层，见下） |
| `PUT /api/issues/{iid}/checklist` 整组替换 | 该端点 description：「全量覆盖语义：提交的 items 即最终清单，未包含的旧条目会被删除」 | 端点 description |
| 列表参数 `q` 在内存里全量过滤 | `GET /api/projects/{id}/issues` 的 summary 与 `q` 参数 description（匹配标题、正文、作者 login、编号、纯数字序号） | summary 与 Query 参数表 |
| `collab` 只嵌在 `GET /api/issues/{iid}` 详情里，列表项没有 | 详情响应 schema 里 `collab` 的 description；列表项 schema 的说明 | 成功响应字段表 |

由此得出一条口径：**`docs/api.md` 面向 REST/自动化消费方（CI、脚本、`fsk_` API Key 集成），不是 agent 的入口**。Agent 走 Fast Ship MCP（`/mcp`，OAuth 授权，工具清单见 [oauth-mcp.md](oauth-mcp.md)）：MCP 工具描述才是 agent 的说明书，`docs/api.md` 不与它竞争。改 spec 时若新增了「agent 必须提前知道」的语义，正确的落点是 MCP 工具描述或本目录的架构文档，不是再往 `docs/api.md` 手写一段。

一个已知的表达残留：handler 里再收紧一档（例如「仅 API Key」）时，spec 仍列两个 security 档，生成文档的**鉴权**行就看不出这层拒绝，只能从 summary/description 读到。这是 `security` 数组本身表达不了 per-handler 拒绝的局限，不是生成器的 bug；要彻底消除只能给这类端点单独拆一个 security 定义，暂不做（收益小，又会把「两档都能进门」的真实路由声明改错）。

## Web 的 TypeScript

前端类型同样从这份 yaml 生成，`web/src/types/api.gen.ts` 是 openapi-typescript 的原始输出，提交进 git，CI 校验它和 yaml 一致。

手写类型改成对生成类型的引用：`web/src/types/global.d.ts` 引入 `api.gen` 后变成模块，全局声明随之失效，因此用 `declare global` 包一层别名；`web/src/lib/api/*.ts` 直接 `import type { components } from "@/types/api.gen"` 后别名。schema 名以 `api.gen.ts` 里 `components["schemas"]` 的实际键为准，例如 `Issue`、`T3ThreadItem`、`Bot`。

生成类型表达不了的继续手写，且只声明差异：`IssueTimelineEvent` 只覆盖 `payload`、`BotScheduleRun` 只收窄 `status`/`trigger_source`、`CreateDocumentPayload.parent_id` 保留表单三态（契约的 create 不允许 null）。query 参数结构与纯前端类型（如 `ApiResponse<T>`、UI 状态）也没有对应 schema，保持手写。

## 设计决策

### 单文件，不拆外部 `$ref`

路由和 schema 放在同一个 yaml 里。拆文件之后，codegen 和 apidocgen 都要解析跨文件引用，换来的只是单文件变短。文件内 `$ref` 够用。

### codegen 只生成类型

`oapi-codegen.yaml` 里 `generate.models` 为 true，不生成路由，也不生成 server interface。路由注册、中间件和字段级权限留在 `router.go` 与 handler。生成代码接管不了「JWT 与 API Key 都能进门，某个字段只有 JWT 能写」。

可选对象字段按配置保持切片而不是指针（`prefer-skip-optional-pointer-on-container-types`）。`date-time`、`uuid`、`email` 都映射成 `string`，和现在响应里的 RFC3339 字符串一致。

### 信封用 allOf

成功响应写成 `allOf: [Envelope, { properties.data: 具体类型 }]`。`{code, message, data}` 只定义一次，每个端点只收窄 `data`。oapi-codegen 因此把 `Envelope.Data` 生成成 `interface{}`，不会为每个端点再造一个响应包装类型。handler 继续用现有的 response 助手写信封。

### `x-go-type` 复用 model 枚举

`IssueState`、`IssueSource`、`IssueWorkflowStatus` 等枚举在 spec 里用 `x-go-type` 指回 `server/internal/model`。生成结果是别名，例如 `type IssueState = model.IssueState`。业务代码继续用 model 里的常量，不要在 `api.IssueState` 和 `model.IssueState` 之间来回转。

### 别名还是直接用生成类型

迁移已完成：handler 请求体直接绑定 `api.*JSONBody` / `api.*Request` 生成类型（或经 `service/api_types.go` 里的同名别名），service 响应直接构造 `api.*`。生成类型把可选字段做成指针，`api.Ptr`/`api.Deref`/`api.NonEmpty` 用来在边界处转换。

仍保留手写的例外：

- `service.UpdateDocumentRequest` 与 handler 的 `updateDocumentRequest`：`parent_id` 需要 省略/null/字符串 三态，生成类型的 `*string` 表达不了，handler 用 `json.RawMessage` 旁路捕获。
- handler 的 `updateMeInput`/`updateProjectInput`（对应 `api.UpdateProfileRequest`/`api.UpdateProjectRequest`）：字段指针化后 `binding:"omitempty"` 不再跳过显式空串，`{"username":""}` 会误触发校验。手写输入结构绑定，name 等仍 `string + binding:"omitempty,..."` 经 `api.NonEmpty` 折回 nil；`updateProjectInput` 的 description 与 Token 引用字段另有语义，见下节。
- `service.UpdateProjectRequest`：不再别名到 `api.UpdateProjectRequest`——两个 Token 引用字段需要三态（见下节），service 用自己的 `TokenRefUpdate{Set,Value}` 结构表达，handler 解析 RawMessage 后直传。
- `service.ShipResult`：内嵌 `api.ShipResult` 加一个 `json:"-"` 的内部字段。
- `ListLogEntriesRequest`/`ListLogRunsRequest`/`IssueListFilters`：query 参数过滤结构，不是 JSON 载荷。
- `minimaxChatRequest`/`minimaxChatResponse`：出向 MiniMax 调用的载荷，不属于本 API 契约。

新代码默认直接用 `api` 包的类型；仅当绑定/序列化语义与生成类型不等价时，按上面的例外模式手写并在注释里说明原因。

## 更新请求的字段提供语义

`PUT /projects/{id}` 的 `updateProjectInput` 一个结构里并存三种「是否提供」的判定：

- **普通可选字段**（`repository_url`）：`string` 绑定 + `api.NonEmpty`，空串与缺省同义（不修改）。
- **`description`**：`*string` 直传 service，三态——key 缺省或显式 `null` 都解为 nil，保留现值；显式 `""` 清空；非空替换。不能走 `api.NonEmpty`，否则空串被折成 nil，清空不可达（INT-67 的教训之一；另一教训是 service 漏写 `project.Description`，靠 handler→SQLite 全链路回归用例兜底）。
- **Token 引用字段**（`public_github_token_id`、`code_github_token_id`）：`json.RawMessage` 旁路，按「JSON key 是否出现」判 presence——key 缺省保留现值；显式 `null` 或空串清空该用途引用；非空替换（service 校验引用属于当前用户，否则 40420）。`*string` 表达不了这个三态：显式 `null` 与 key 缺省解引用后都是 nil，而两者语义相反（清空 vs 保留）。

`PUT /api/github-tokens/{id}` 的 `title`/`token` 走生成类型的 `*string` 即可：非空才动作、都可缺省，没有「显式空串=清空」的语义。
