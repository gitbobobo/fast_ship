# Fast Ship

自托管的项目交付管理工具：把多个项目的 Issue、版本发布、安装包产物和运行日志收进同一个面板，并为 CI 与 Agent 自动化提供 REST API。

## 界面

| 仪表盘 | 看板 |
| --- | --- |
| ![仪表盘](docs/screenshots/dashboard.png) | ![看板](docs/screenshots/board.png) |

| 问题列表 | 问题详情 |
| --- | --- |
| ![问题列表](docs/screenshots/issues.png) | ![问题详情](docs/screenshots/issue-detail.png) |

| 版本与发货 | 项目文档 |
| --- | --- |
| ![版本与发货](docs/screenshots/version.png) | ![项目文档](docs/screenshots/documents.png) |

| 运行日志 | |
| --- | --- |
| ![运行日志](docs/screenshots/logs.png) | |

## 功能

- **项目**：每个项目可关联一个 GitHub 仓库（owner/repo + token），定时增量同步 Issue；不关联也可作为纯内部项目使用
- **问题**：列表与看板两种视图，统一展示内部和 GitHub 来源的 Issue，新建 Issue 可一键发布到 GitHub；内部工作流状态（待处理 / 开发中 / 已完成）、任务清单、评论、未读提醒、标签过滤
- **版本**：维护 Release Notes、上传安装包产物，一键发货自动完成打 tag、建 GitHub Release、上传产物；Ship Hook 可在发货成功后自动评论、关闭或流转关联 Issue
- **仪表盘**：各项目未解决 Issue 分布、近 30 天每日解决趋势
- **日志**：通过 API Key 上传运行日志，按 run 聚合、检索与清理
- **文档**：项目内 Markdown 文档，支持树状组织
- **AI 辅助**：配置自有模型接口后，可生成 Issue 标题与任务清单建议
- **Agent 集成**：Agent 走已连接的 Fast Ship MCP（OAuth 授权，工具见 [docs/internal/oauth-mcp.md](docs/internal/oauth-mcp.md)）；`fsk_` API Key 与 REST 保留给 CI/自动化，REST 参考见 [docs/api.md](docs/api.md)

## 技术栈

- `server/`：Go 1.27 + Gin + GORM + SQLite（WAL）
- `web/`：React 19 + Vite + Tailwind CSS 4 + React Router + TanStack Query + Zustand

## 快速开始

环境要求：Go 1.27、Node.js 22.13+、pnpm。

```bash
pnpm --dir web install
make dev
```

同时启动：

- 后端 API：`http://localhost:4888`
- 前端开发服务：`http://localhost:4999`（`/api` 经 Vite 代理转发到后端）

打开 `http://localhost:4999/register` 注册首个账号后进入仪表盘。按 `Ctrl+C` 同时停止前后端。

### 常用命令

| 命令 | 说明 |
| --- | --- |
| `make dev` / `dev-server` / `dev-web` | 同时或单独启动前后端开发服务 |
| `make build` | 构建后端二进制与前端产物 |
| `make test` | 运行后端与前端测试 |
| `make lint` | Go 格式检查 + `go vet`，前端 ESLint + TypeScript 校验 |
| `make tidy` / `make clean` | 整理 Go 依赖 / 清理构建产物 |

## 配置

后端默认读取 `server/configs/config.yaml`，可用 `CONFIG_PATH` 指定其他文件：

```bash
# 指定的配置文件必须自带合法密钥（占位值会被启动校验拒绝，且指定
# CONFIG_PATH 后 make dev 不再注入开发密钥）
CONFIG_PATH=/path/to/config.yaml make dev-server
```

主要配置项：

| 配置 | 默认值 | 说明 |
| --- | --- | --- |
| `server.port` | `4888` | API 监听端口 |
| `server.web_dist_dir` | 空 | 设置后由后端直接托管前端 SPA（生产模式） |
| `database.path` | `./data/fast_ship.db` | SQLite 数据库文件 |
| `jwt.secret` / `jwt.expire_hours` | — / `24` | JWT 签名密钥（必填，空值或公开占位值会拒绝启动）与有效期 |
| `encryption.key` | — | 32 字节 AES 密钥（必填），用于加密存储 GitHub Token；空值或公开占位值会拒绝启动 |
| `upload.max_file_size` / `storage_path` | `500MB` / `./data/uploads` | 产物与附件上传 |
| `issues.auto_sync_*` | 开启，每 15 分钟 | GitHub Issue 自动同步 |

环境变量可覆盖配置：`FAST_SHIP_` 前缀（如 `FAST_SHIP_SERVER_MODE=release`），以及专门的 `JWT_SECRET`、`ENCRYPTION_KEY`、`FAST_SHIP_WEB_DIST_DIR`。

## 部署

根目录 [Dockerfile](Dockerfile) 构建整站镜像：编译前端产物与后端二进制，运行时由 Go 直接托管 SPA，数据落在 `/app/data`（SQLite + 上传文件）。

```bash
docker build -t fast_ship .

# 生成后注入；用占位值或缺省启动会直接失败（INT-221）。
# ENCRYPTION_KEY 支持 16/24/32 字节，推荐 32 字节；openssl rand -hex 16 的输出即 32 字符
export JWT_SECRET="$(openssl rand -hex 24)"
export ENCRYPTION_KEY="$(openssl rand -hex 16)"

docker run -d -p 4888:4888 \
  -e JWT_SECRET -e ENCRYPTION_KEY \
  -v fast-ship-data:/app/data \
  fast_ship
```

> 曾用公开默认值（`change-me*`）运行过的实例需要轮换，且注意：升级到本版
> 之后应用会直接拒绝以旧钥启动，轮换要在**升级前**的旧版本上完成：
>
> 1. 库存凭据明文不可读回（界面只显示前缀），且旧密文用的正是公开占位
>    密钥、应视为已泄露：请到 GitHub / Forgejo / 模型提供商吊销旧 token
>    并生成新值，列出需要重建的集成清单。
> 2. 在旧版本配置里把 `ENCRYPTION_KEY` 换成新的随机值并重启（旧版本不校验
>    密钥占位值，可正常启动），然后在界面录入第 1 步生成的新凭据——新密文
>    以新钥加密。
> 3. 把 `JWT_SECRET` 换成新的随机值并重启，所有已签发登录态随之失效，重新登录即可。
> 4. 完成后再升级到新版本。
>
> 没有保留价值的数据（如仅试部署过的实例）可直接清空数据库重来。项目暂无
> 脱机重加密工具；需要批量迁移大量密文的部署，请先在 issue 里反馈。

推送 `v*` 格式的 Git tag 会触发 GitHub Actions 构建并推送多架构镜像到 `ghcr.io/<owner>/<repo>`，同时打上对应 tag 与 `latest`：

```bash
git tag v1.0.0
git push origin v1.0.0
```

`server/docker-compose.yml` 提供仅后端的编排示例。

不使用 Docker 时，也可以 `make build` 后设置 `FAST_SHIP_WEB_DIST_DIR=web/dist` 直接运行单个二进制。

## 项目结构

```text
fast_ship/
├── server/               # Go 后端（cmd/server 入口，internal/ 分层）
├── web/                  # React 前端（src/routes 页面，src/lib 请求与状态）
├── scripts/dev.sh        # 开发服务编排
├── .agents/skills/       # 仓库内部 Agent 技能（发版流程、端到端验证）
├── docs/api.md           # REST 参考文档（由 make api-docs 生成，勿手改）
├── docs/screenshots/     # 界面截图
├── Dockerfile            # 整站镜像
└── Makefile              # 统一命令入口
```

## 从 fast-ship 技能迁移

仓库不再包含 `skills/fast-ship` 分发目录：技能文件已删除，我们不再分发它，也不再在界面或文档里提示安装。Agent 的新入口是站点自带的 Fast Ship MCP（`{public_url}/mcp`，OAuth 授权，用户在「设置 → 已授权的应用」里管理与吊销）；工具清单与授权模型见 [docs/internal/oauth-mcp.md](docs/internal/oauth-mcp.md)。

公开 REST 与 `fsk_` API Key **没有变、也不废弃**，仍适合 CI、脚本和自定义集成，参考见 [docs/api.md](docs/api.md)。从技能迁走不意味着现有机器人脚本要重写。

旧用户清理（**我们不会代为删除**，两者都在你自己的机器上，是否还留着由你决定）：

- 本机之前安装过的技能副本（例如某 agent 目录下的 `fast-ship` skill 目录）；
- `~/.config/fast-ship/config.yaml`：旧技能的本地凭证/地址配置，新入口不需要它。

仍想用 REST 的自动化，不需要那个配置文件：请求里带 `Authorization: Bearer fsk_…` 即可。

## 代码托管

代码托管在 Forgejo（[fj.frp.musiver.cn/fjbobo/fast_ship](https://fj.frp.musiver.cn/fjbobo/fast_ship)），提交与 Pull Request 请前往 Forgejo；GitHub 仓库是只读推送镜像，公开 Issue 仍在本仓库提。`v*` tag 经镜像同步触发 GitHub Actions，发布多架构镜像到 `ghcr.io/gitbobobo/fast_ship`。

## License

[MIT](LICENSE)
