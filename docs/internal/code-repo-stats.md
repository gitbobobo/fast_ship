# 代码仓统计（INT-250）

仪表盘「代码规模」「代码变更」两块的数据采集侧（需求 INT-250）。契约以
`server/api/openapi.yaml` 的 `DashboardCodeScale` / `DashboardCodeChanges` 一
组 schema 为准；读侧的前端约定见 `dashboard-empty-states.md`。

## 总体结构

```
projects(显式绑定代码仓) ──► 采集轮（每小时 + Kick）
    │                            │
    │                    codestats.Collector（server/internal/codestats）
    │                            │ 裸克隆 + fetch + scc 统计 + numstat
    ▼                            ▼
code_repo_syncs / code_repo_daily_changes（SQLite，AutoMigrate）
    │
    ▼
DashboardService.GetOverview 只读库（绝不现场克隆/统计）
```

- 采集器：`service.CodeRepoCollector`（`server/internal/service/code_repo_stats.go`），
  串行驱动（scc 的 processor 是包级全局状态，且 SQLite 单连接，并发无收益）。
- 统计执行：`codestats.Collector`（`server/internal/codestats`），凭证由服务层
  拼好 `Spec` 传入，本包不接触任何凭证来源。
- 存储：`repository.CodeRepoStatsRepository`。`code_repo_syncs` 以 repo_key 为主键
  （一行 = 一个部署内唯一的代码库），`code_repo_daily_changes` 以
  (repo_key, date) 为复合主键，前缀查询天然走主键，无额外索引。

## 克隆存储路径与清理

- 裸克隆固定放 `<数据库文件所在目录>/repos/<integrationID>/<owner>/<repo>.git`
  （容器内即 `/app/data/repos/...`，本地 dev 是 `server/data/repos/...`）。
  不新增配置项。根目录在 `codestats.New` 里一律绝对化：默认配置的
  `./data/fast_ship.db` 推出相对路径 `data/repos`，而 git 的工作目录与目标
  路径都基于它，相对路径会让克隆落到 `data/repos/data/repos/...`（单测
  `TestCodestatsRootDirAbsolutized` 钉住）。
- 目录名就是 repo_key（`<integrationID>/<owner>/<repo>`，小写归一；空集成 =
  内置 `github-default`）加 `.git` 后缀。RepoKey 段非空且不含 `..`（路径安全
  防御，见 `codestats.validateRepoKey`）。
- 清理时机，全部在采集轮收尾（`cleanupUnreferenced`）：
  - 候选集 = `Collector.List()`（磁盘目录）∪ `ListAllSyncKeys()`（采集行）。
    只看磁盘清不掉「有行没目录」的仓库（凭证失败、首次克隆就失败），解绑
    后这些行会永久留着。
  - 两处枚举任一失败，本轮不清理，下一轮再清（都是现状枚举，幂等）。
  - 孤儿 `Remove`（删目录 + 逐级清理变空的 owner/integration 祖先目录）并
    删两表的库行。
  - 不看搁置状态：搁置项目仍引用克隆，不会触发清理；恢复搁置因此零成本。

## 凭证来源与令牌不落盘

凭证解析只在服务层发生（`CodeRepoCollector.buildSpec`）：

- 内置 GitHub（`github-default`）：走 `PRGitHubClients.ClientFor` →
  `ResolveInstallation(ctx, "owner/repo")` → `Bearer(ctx, installationID)`（安装
  令牌面在 `GitHubClient` 接口之外，按窄接口断言取用，与投递对账
  `hookDeliveryAccess` 同一模式）。克隆 URL = 本部署 GitHub Web 基址
  （`githubWebBase(cfg)`，GHE 部署不回落公共 github.com）。
- Forgejo：`ForgeClientSource.GitSyncCredentials(ctx, integrationID)` 返回
  (webBase, 明文 PAT)——**AES 解密只发生在 ForgeClientSource 内**（与审查链路
  同一密钥 `cfg.Encryption.Key`），采集器不自持密钥、不缓存明文、不打日志。
  克隆 URL = webBase + "/" + owner/repo + ".git"。
- Forgejo 的 git-over-HTTP 认证形态是 Basic，用户名取 `git`、密码取 PAT
  （Forgejo/Gitea 对「密码 = 令牌」不校验用户名是否存在）。若目标实例行为
  不符，只需调整 `buildSpec` 里这一行编码，其余机制不变。

令牌的传递路径（`codestats/git.go`）：

```
HeaderValue ─► GIT_CONFIG_VALUE_0 环境变量 ─► git 进程内配置 ─► 请求头
```

- `GIT_CONFIG_COUNT=1` + `GIT_CONFIG_KEY_0=http.<scheme>://<host>/.extraheader`
  + `GIT_CONFIG_VALUE_0=<HeaderName>: <HeaderValue>`：环境变量配置是进程级
  的，git 结束即消失，**绝不写入 .git/config**；按 scheme+host 作用域注入，
  重定向到其它主机不会外泄令牌。URL 无 host（本地路径测试形态）时退回全局
  `http.extraheader` 兜底。
- 令牌绝不出现在命令行参数（`ps` 可见）——所有 git 调用都是 `git <args>`
  形式，凭证只在环境变量里。
- `GIT_TERMINAL_PROMPT=0` 防交互挂起。
- 单测锁定：`TestCodestatsTokenNeverPersists` 断言远端调用（ls-remote/clone/
  fetch）带凭证环境变量、本地调用不带、全部调用参数无令牌、`.git/config`
  无令牌无 extraheader。

## 刷新节奏：每小时 + Kick，HEAD 变化才重算

- `Start()` 后台循环：启动先跑一轮，之后每小时一轮；`Kick()`（缓冲 1，合并）
  供项目写路径（`ProjectService` 的 Create/Update/Delete 成功后各调一次）立即
  重跑。绝不阻塞 HTTP 请求路径。搁置/恢复不叫醒：采集集合不看搁置状态，叫醒只
  会白跑一整轮。
- 单仓预算 `codeRepoPerRepoTimeout`（5 分钟）：慢远端、超大展开树或卡住的
  认证不能占住整轮（后面所有仓库、清理、以及所有 Kick 都在排队）；到点 git
  子进程随 ctx 被杀，该仓记 failed。`Stop()` 先取消在跑的一轮再等循环退出。
- 每轮：`ListBoundProjects()`（显式绑定 owner/repo 非空的项目，**不看搁置
  状态**）→ 按 (集成, owner, repo) 去重 → 逐仓：
  1. `EnsureSyncRow`：新仓库建 `cloning` 行（读侧立刻可见「采集中」）；已有
     行不动——ready 行的统计在重采期间保持可读，避免每小时闪烁。
  2. `codestats.Sync`：先 `ls-remote --symref <url> HEAD` 解析默认分支与远端
     HEAD；目录不存在则 `clone --bare --single-branch --branch <branch>`；已
     存在、本地分支 HEAD == 远端 HEAD **且** Spec.KnownStatsSHA == 远端 HEAD
     时整段跳过（**不 fetch、不重算**）；否则 fetch 显式 refspec 后重算统计
     与 30 天 numstat。分支切换（rev-parse 落空）视作变化，显式 refspec 能把
     新分支拉下来。
  3. 落库：成功 → `ready` + 统计 + 整段覆盖 30 天逐日行，**两张表同一事务**
     （写一半就断电会让新 HEAD 配旧日序列，而下一轮看到 stats_sha 已是最新
     就不再重算）；`ErrRepoTooLarge` → `too_large`；其余错误 → `failed` +
     `err.Error()`（采集器保证这是面向用户的中文短句）。HEAD 无变化 → 只推
     进 `LastSyncedAt`（`StatsUpdatedAt` 不动，读侧「统计新鲜度」语义不受
     空轮影响）；落库失败记 failed，下一轮重算。
  4. 自愈：调用方只对 `ready` 行才把库里 `stats_sha` 作为 `KnownStatsSHA` 传下去；
     其余状态（failed/too_large/cloning）一律强制重算。fetch 推进了 ref 但统计
     没落库的窗口（进程被杀、写库失败）靠它恢复，不再靠删克隆重采（fetch 本
     身就能修好半途中断的对象）。
- 单仓库失败只影响该行，不中断整轮；一轮整体有 recover 兜底，panic 只记日
  志不杀循环。真实凭证/真库不可用时按 failed 行落库，绝不 panic。

## 增量统计与可丢弃缓存（`codestats/cache.go`）

稳态每小时一轮的全树导出 + 全量 scc + 全历史 numstat 是空闲期的主要 IO
来源（NAS 生产实测读放大明显）。现在每仓在裸仓目录内落一份
`codestats-cache.json.gz`，把「上一提交的单文件代码量」与「逐日增删聚合」
两半分开缓存：

- **可丢弃副本，不是落库凭证**：文件缺失、gzip/JSON 解析失败、`cacheVersion`
  不匹配一律返回两半全失效，静默回落全量；缓存故障绝不让 Sync 失败。写盘
  是同目录临时文件 + `os.Rename` 原子替换（读方看不到半截文件），失败静默
  放弃。文件落在裸仓目录内，`Collector.Remove()` 删克隆时一并带走。
- **两半互相独立**：`Code` 与 `Daily` 各自 `Valid` + `HeadSHA`，任一半失效
  只影响自己。`checkAttrs` 有批次失败时不落该半（不完整的排除口径不能被
  固化）；仓库含非 UTF-8 路径时本次结果照常返回但不落 `Code` 缓存（scc JSON
  会把非法字节替换成 U+FFFD，无法与 git 原始路径字节无损对应）。两半都纯
  命中缓存时不重复写盘。
- **代码量三路**（`countCode`）：同 HEAD 命中缓存则零重算（覆盖「统计已算
  好但上一轮落库失败」的 retry 窗口）；否则用 `git diff --raw --no-renames
  -z --abbrev=64 <prev> <sha>` 拿变更集做增量；任一前提不成立回落全量。
  增量闸门：变更路径 > 2000 条、或待导出路径按唯一 OID 累加的 blob 总字节
  > 64 MiB、或变更集含 `.gitattributes`（基名命中，含子目录）、或出现非
  UTF-8 路径、或 `prevSHA` 已被 gc 掉，都回落全量。
- 增量导出：临时 `GIT_INDEX_FILE` + `update-index -z --index-info` 灌入变更
  条目**和目标提交树里的全部 `.gitattributes`**（不落工作区），再用
  `checkout-index --stdin -z` 只把变更文件写进工作区——不做全树 `read-tree`。
  灌 `.gitattributes` 是为了让 `working-tree-encoding`/`eol` 等检出属性与
  全量导出逐字节一致。
- **逐日三路**（`dailyChanges`）：同 HEAD 命中缓存则零重算；否则先校验
  `prevSHA` 确在 `sha` 的**有界 first-parent 链**上（`rev-list --first-parent
  --max-count=5000`，防 force-push 换历史）且 `diff --name-only --no-renames`
  未触及 `.gitattributes`，满足则只扫 `prevSHA..sha` 段并合并进缓存；不满足
  回落全量。`--no-renames` 是必须的：把 `.gitattributes` 原样改名成普通文件
  时，开启重命名检测的 `--name-only` 只输出新路径会漏判。
- 缓存里的逐日聚合存**原始 UTC 日**（未来日不提前折算），输出时才折到今天
  并裁窗；过期日（早于窗口起点）在合并时丢弃。
- 需要 stdin 的 git 调用（`update-index --index-info`、`cat-file
  --batch-check`、`checkout-index --stdin`）只走包内默认 runner：注入的
  `Options.GitRun` 契约不带 stdin，此时增量路径整体回落全量，假实现保持
  向后兼容。
- 改动排除规则、聚合方式或升级 scc 时必须 `cacheVersion` +1：旧缓存靠这个
  整体失效，不靠删裸仓。
- 对照与边界测试：`cache_test.go`（损坏/版本不匹配/原子写/命中不重写）、
  `incremental_test.go`（增量与全量同口径、`.gitattributes` 改名与内容变更
  回落、非 UTF-8 路径不落缓存、强制推历史回落、闸门超限回落）。

## git 子进程与僵尸回收

- Unix 下每个 git 子进程都在独立进程组里跑（`git_unix.go` 的
  `Setpgid`），ctx 取消/超时按组 `SIGKILL`，一次带走整棵子树；`WaitDelay`
  只给管道排水留宽限，`exec.ErrWaitDelay` 或 ctx 已取消后再补杀一次
  进程组——os/exec 在主进程退出后停止 context watcher，仅靠 `Cancel` 覆盖
  不到「主进程已退、孙进程仍攥着管道」那条路径（`git_unix_test.go` 钉住）。
  非 Unix 平台没有进程组语义，退回 os/exec 默认行为。
- 容器侧 `Dockerfile` 装 `tini` 作 PID 1（`ENTRYPOINT ["/sbin/tini", "--"]`）：
  转发信号并收割孤儿，避免按组终止后残留的子进程在容器里积成僵尸。

## >2GB 跳过

- 上限固定 `2 << 30` 字节，不新增配置。
- 体积用 `git count-objects -v` 的 `size + size-pack`（KiB × 1024）估算——两
  个数字覆盖松散与打包对象，一次本地调用，不遍历目录。
- 超限：删掉克隆（磁盘不被无人统计的仓库占住）、返回 `ErrRepoTooLarge`（可
  `errors.Is` 判定）、错误信息含面向用户的「仓库超过 x MB 上限，已跳过」。
- 已知代价：超限仓库每轮重新克隆再删除（ls-remote 无法预知体积）。仓库量
  级小时可接受；若成为问题，可在服务层跳过状态为 too_large 的行（以放弃
  「仓库缩容后恢复」为代价）。

## 统计口径

### 代码量（scc，库方式内嵌）

- 用 `github.com/boyter/scc/v3@v3.6.0` 的 `processor` **库**统计（非 exec 二进
  制）：实测 `processor.Process()` 对存在的目录正常返回、JSON 可经
  `FileOutput` 写临时文件再读回，不触发它的 `os.Exit(1)`（那只在输入路径不
  存在时发生，调用前自证目录在）；选库方案因此免掉 Dockerfile 里的第二个
  二进制。processor 全局状态经包内 `sync.Mutex` 串行化，每次调用前重设全部
  全局变量。
- 内存护栏：scc 库模式不调 `ConfigureGc()`，其包内 `gcPercent`
  保持 `-1`、`GcFileCount` 默认 10000——文件数达阈值时 `fileProcessorWorker`
  会执行 `debug.SetGCPercent(-1)`，把**整个服务进程**的自动 GC 永久关掉。
  所以调用前把 `GcFileCount` 顶到 `math.MaxInt`，并把 `FileProcessJobWorkers`
  封顶到 8（默认 `4*NumCPU`，12 核就是 48）：每个 worker 持有一份文件内容，
  份数直接放大峰值内存；32k 文件 / 322MB 的树实测 8 份 0.87s 对应默认
  0.68s，再降到 2 份就是 1.92s（单仓预算 5 分钟，不值当）。目录遍历的
  `DirectoryWalkerJobWorkers` 默认就是 8，不动。统计结束后仅在
  `HeapInuse` 超过 96MB 时调 `debug.FreeOSMemory()`（一次完整 GC + 归还
  堆页，小仓库不值得为几 MB 触发）。`TestCountLanguagesDoesNotDisableHostGC`
  钉住宿主 GOGC 不被改写。
- 工作区：临时 `GIT_INDEX_FILE` 上跑 `git read-tree <sha>` +
  `git --work-tree=<tmp> checkout-index -a --prefix=<tmp>/`，把提交树平铺到
  临时目录（裸仓库无工作树必须显式覆盖 `--work-tree`；主索引与裸仓配置一律
  不动）。
- 扫描用 scc 的**单文件模式**（`processor.Files = true`）拿逐文件明细，由
  `aggregateFiles` 聚合成语言明细（全量、增量、缓存命中三条路径共用同一
  聚合，产出口径逐字节一致）。scc v3.6 在该模式下会把整批 `*FileJob` 连同按行分配的
  `ComplexityLine []int64` 留到 `Process()` 结束，所以按 2000
  文件 / 16 MiB 双上限分批（`collectSCCBatches`）扫：真正的峰值内存边界
  是字节上限，文件数只是批次粒度（2000 让「大量小文件」的仓库少调几次
  `Process()`）；单文件本身超字节上限时独占一批，不丢文件。
- 分批扫描的额外约束（scc 库模式的全局副作用，`scc.go`）：
  - `Process()` 每次都调 `ProcessConstants()`，而它只往 `ExtensionToLanguage`
    追加、从不重置，不处理就会每批永久多出一份副本（553 个键 ≈ 1MB，常驻
    进程单调增长）。首批结束后快照干净映射，后续每批结束复位
    （`restoreExtensionBaseline`，保留首份的条目与次序）。
  - 收尾必须把 `DirFilePaths` / `FileOutput` / `Files` 复位（`runSCC`）：
    路径指向的临时目录随后就被删，而 scc 的 `Process()` 会对每条传入路径
    `os.Stat`，失败就 `os.Exit(1)` 带走整个进程。
  - 取不到文件大小（`d.Info()` 失败，文件在遍历与扫描之间消失）的路径直接
    跳过，不交给 scc：宁可少计一个文件，也不能让一次瞬时消失把常驻服务打挂。
    `TestCountFileStatsDoesNotGrowSCCGlobals` 钉住前两条。
- `IgnoreGenerated=true` 叠加 scc 自带的生成文件识别；我们自己的排除规则在
  统计前已从工作区删掉对应文件，scc 看到的就是统计集合本身。
- scc 自带的忽略文件检查**全部关掉**（`GitIgnore`/`Ignore`/`SccIgnore`/
  `GitModuleIgnore` = true）：口径是「HEAD 的全部代码行减本文里写明的排除
  清单」，不能让仓库自带的 `.gitignore`/`.ignore`/`.sccignore` 再暗减一层
  （被 tracked 但匹配 .gitignore 的 golden fixture、被模板误伤的目录都属于
  仓库内容，且差异逐仓不同、无法解释）。`TestCodestatsCountsTrackedButIgnoredFiles`
  钉住这个口径。
- 导出后先删掉非普通文件（`pruneNonRegularFiles`）：`checkout-index` 会如实
  还原符号链接，而 scc 遍历时不区分链接——仓库里放一个指向 `/dev/zero` 的
  `.sccignore` 就能把串行采集卡住，指向树外的链接也会被算进代码量。
- `CodeLines` = Σ 各语言 `Code`（**只算代码行**，不含注释与空行）；语言明细
  （name/code/comment/blank/files）按 scc JSON 原样落 `languages_json`，读侧
  按 code 降序展开。

### 排除规则（代码量与 numstat 共用同一份函数，`codestats/exclusions.go`）

- 锁文件：`pnpm-lock.yaml`、`package-lock.json`、`yarn.lock`、`bun.lockb`、
  `go.sum`、`Cargo.lock`、`composer.lock`、`poetry.lock`、`Gemfile.lock`。
- 目录：任一祖先目录为 `vendor/` 或 `node_modules/` 即整文件排除。
- 文件名按 `.` 切分后任一段是 `gen`：`gen.go`、`gen.ts`、`gen.go.txt`、
  `x.spec.gen.js`、`api.gen.ts` 均命中（`generate.go`、`generator/main.go` 不命中）。
- 压缩/二进制后缀：图片、字体、音视频、压缩包、可执行与对象文件、
  `.min.js/.min.css/.map` 等（列表见 `excludedSuffixes`）。
- `.gitattributes` 的 `linguist-generated` / `linguist-vendored` 标注：`git
  check-attr --source=<sha> -z --all --`（分批 ≤400 路径避开 ARG_MAX；GitRun
  契约不带 stdin）一次性判定当前提交的树，命中的路径同被排除。不做自己的
  属性匹配实现。某一批 `check-attr` 失败只放弃该批（已解析的批次照样生效，
  纯路径规则仍兜底），不因单批失败把整仓的 linguist 标注作废。
- 单测：`TestCodestatsPathExcluded`（纯路径表）、`TestCodestatsNewAttrExclusions`
  （-z 三元组解析）、`TestCodestatsSyncCloneFetchHeadChangeAndStats`（真实仓
  库端到端）。

### 逐日变更（numstat）

- `git log --first-parent --numstat -z --since-as-filter=@<30 天前 00:00 UTC>
  --pretty=format:%H%x09%ct`：只走默认分支主线。
  - `-z`：非 -z 输出时 git 会给含非 ASCII / 特殊字符的路径加引号并按 C 风格
    转义（`"vendor/\344\270\255.go"`），那种字符串让所有排除规则失配
    （祖先目录基名成了 `"vendor`），逐日增删就会把 vendor、锁文件、生成文件
    的行数也算进去，与「代码规模」卡口径不一致；路径里还可能含制表符/换行，
    只有 NUL 分隔能可靠切分。重命名由 git 直接给出新旧两段，取新路径。
  - `--since-as-filter` 而不是 `--since`：后者在遇到第一个旧提交时就停止
    继续遍历，committer 时间非单调（rebase/cherry-pick、时钟偏移）的仓库会
    漏算窗口内但排在旧提交之后的变更。该选项需 git ≥ 2.37（Docker 运行阶段
    的 Alpine git 与当前开发机均满足）。
  - `--first-parent` 下 merge 提交**会**产生 numstat（与第一个父提交比），
    即「合并进来的分支改动」全记在合并当天。这是主线取舍：逐日图回答的是
    「默认主线上每天变了多少」，squash 合并与普通合并因此口径一致。
- 逐提交解析（`<sha>\t<committer Unix 时间戳>` 头行），按 **UTC committer
  date** 归日；`--since-as-filter` 与窗口边界同用 committer date。遍历目标是
  固定提交 SHA（不是浮动 ref），避免遍历与统计之间 ref 又前进。解析保留
  **原始 UTC 日**（未来日不提前折算），由输出组装时再折到今天。
- 物理行 = 加行 + 删行（含注释与空行——numstat 的天然口径）；二进制文件的
  `- -` 行跳过；重命名取改名后的路径再过排除规则。
- 输出固定 30 条（含今天，UTC），缺日补 0，整段覆盖落库。未来时间戳（时钟
  漂移）按今天兜底。
- `-z` 版面是 git 的未文档化输出，所以 `parseNumstatZ` **遇到偏差就返回
  error**（缺新增/删除列、路径没有 NUL 收尾、重命名缺新旧路径、截断在半条
  记录），该仓当轮记 failed，下一个周期重来。绝不静默 break 交出一份偏小的
  增删数——错数在仪表盘上看起来和真数一样，比失败更难查。
  `TestCodestatsParseNumstatZRejectsMalformedLayout` 锁定这四种偏差。
- **末尾是特例，不能当截断**：输出里最后一个块没有块分隔；最老的那个提交若
  恰好是空提交（或与第一父树相同的空合并），末尾就停在头行 `<sha>\t<ct>` 上，
  后面什么都没有（实测 git 2.50）。把它当「头行未收尾」会让每个健康仓库每轮
  都记 failed、两卡同时失去该仓——`TestCodestatsDailyHandlesEmptyOldestCommit`
  用真实 git 锁定这一版面（反证：把该分支改回 error 时该用例失败）。

## 仪表盘读侧口径（`DashboardService.GetOverview`）

只读库，绝不现场克隆或统计；代码审查可见读侧只调
`CodeRepoStatsRepository` 的三个查询（`ListUserProjects` / `ListByRepoKeys` /
`ListDailyByRepoKeys`）。

参与集合：当前用户**未搁置**项目；只有 `code_github_owner`/`code_github_repo`
非空的项目算「已绑定」。`repo_key = lower(integrationID or "github-default")
/ lower(owner) / lower(repo)`（`repository.CodeRepoKey`）。

### code_scale（代码规模）

- 按 repo_key 去重：共用仓库多项目只出一行，`project_ids`/`project_names`
  列出引用它的项目（**项目名升序**，ids 与 names 对应）。
- `code_lines`/`languages` 只在 `status=ready` 时取库里的统计；非 ready 行
  `code_lines=0`、`languages=[]`、带 `error` 原因（库里 `error_message` 优先，
  空则按状态给默认中文短句）；无采集行按 `pending` + 默认原因。
- `total_code_lines` = Σ ready 行的 code_lines（非 ready 不计入，不可当真实
  零）；仓库按 code_lines 降序，同值按 owner/repo 升序。
- `head_sha` 只在 ready 且有值时返回（统计对应的提交）。

### code_changes（代码变更）

- `projects` = 全部未搁置项目（含未绑定/采集失败的）：绑定的 ready 仓库带
  `repo_key`（前端据此可选）；未绑定 → `unavailable_reason="未绑定代码仓"`；
  failed/too_large/pending/cloning → 固定状态短句（「代码仓采集失败」/「仓库超过
  大小上限，已跳过」/「尚未采集完成」/「正在采集代码仓」），`repo_key` 缺省
  （契约：无法采集时省略）。**这里不给原始报错**：它只是下拉项行尾的一行小字，
  塞 git 的整句报错（含克隆地址与端口）既读不懂也会被截断；原始原因留在
  `code_scale.repos[].error`，由卡片的 title/aria-label 带出。
- `repos` = 已被未搁置项目引用的 repo_key 去重（保持首现顺序），每条带
  `status` 与 `daily` 固定 30 条（缺日补 0，含今天；窗口与 daily_resolved/
  flow 的 UTC 口径一致）。

### 降级语义

- `codeStats` 依赖为 nil 或任一查询失败：对应块 `complete=false`、结构完整
  （空数组而非缺省字段），整页绝不 500；两块各自独立降级（如 daily 查询失
  败只降 code_changes）。
- 成功但数据为空：不置 complete（契约「complete 仅降级时返回 false」），前
  端按空态渲染（「暂无已绑定代码仓的项目」）。
- 前端约定（块级 complete=false 显示「暂不可用」、加载/失败不渲染旧值）见
  `dashboard-empty-states.md`。

## 已知限制

- **绑定仓库不等于已授权读仓库**：任何能编辑项目的成员都能填仓库地址，采集
  随后用部署级凭证（App 安装令牌 / Forgejo PAT）读取。返回给用户的是「该仓库
  可见」这一事实与聚合统计（HEAD、语言行数、逐日增删），不是文件内容；与既有
  「项目绑定仓库 → 机器人用部署凭证同步 issue」的模型一致。要收紧就得在绑定
  时校验操作者对该仓库的读权限。
- **>2GB 是事后判定**：先克隆/fetch 再量体积，压缩体积也不限制展开体积；超
  限仓库每轮重新克隆再删除。
- **git 传输只继承自定义 CA，不走 forges 客户端的网络策略**：集成配的
  `CACertPEM` 会写成临时 PEM 经 `GIT_SSL_CAINFO` 喂给本轮 git（自签实例可
  采）；但 `AllowPrivateNetwork` 与重定向守卫只作用于 API 客户端，git 子进程
  用系统网络配置连接。需要收紧就在采集前按同一策略校验主机。
- **采集在 API 进程内串行执行**（scc 全局状态 + SQLite 单连接）：单仓导出 +
  统计会占用一段 CPU/磁盘，由 5 分钟单仓预算限制它不会无限占住整轮。
