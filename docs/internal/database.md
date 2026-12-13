# 数据库

SQLite（glebarez/modernc 驱动，纯 Go 无 CGO），单文件 `database.path`。连接固定一个（`SetMaxOpenConns(1)`），靠 `busy_timeout` 串行化竞争。DSN 的唯一来源是 `server/internal/pkg/sqlitedsn`（`Prod` 业务库 / `SelfLog` 日志库），启动代码与基准测试都从它取，不要再手抄一份。PRAGMA 全局口径：`foreign_keys(1)`、`journal_mode(WAL)`、`synchronous(NORMAL)`、`busy_timeout(30000)`，外加 `cache_size(-2000)`（页缓存 ~2MB）、`temp_store(FILE)`（排序/去重溢写临时文件，没有内存上限）、`mmap_size(0)`（关闭内存映射读）。日志库 `self_logs.db`（见 `docs/internal/self-logs.md`）同口径，页缓存 ~1MB/连接。

**临时文件落点**：`temp_store(FILE)` 的溢写目录按 SQLite 的搜索顺序取 `SQLITE_TMPDIR` → `TMPDIR` → `/var/tmp` → `/usr/tmp` → `/tmp`。镜像默认 `ENV SQLITE_TMPDIR=/app/data/tmp`（数据卷内），避免部署把 `/tmp` 挂成 tmpfs 时溢写页又吃回 cgroup 内存。进程在打开任何 SQLite 库之前做两件事：建目录（卷挂载会盖掉镜像里建的目录），以及删掉 `etilqs_*` 残留——SQLite 只在正常关闭时删除临时文件，被 OOM/SIGKILL 杀掉时残留会一直吃数据卷容量。建目录失败只告警，SQLite 按自己的顺序回退，不拖成崩溃循环。部署侧改这个变量时，确保它是可写、容量足够、且不被两个实例共用的大盘。

**GC 默认**：镜像 `ENV GOGC=25`、部署侧常显式传 `GOGC`/`GOMEMLIMIT`（如 `GOGC=50`/`GOMEMLIMIT=512MiB`），环境变量覆盖镜像默认值。GOGC 调小让 GC 更频繁、堆峰值更低，代价是弱 CPU 机器上的 CPU 与尾延迟；排查常驻内存时先看容器实际环境变量，不要按镜像默认值推断。

**内存边界与回退**：这三条 PRAGMA 曾取高延迟优化口径（`cache_size(-16000)` 16MB、`temp_store(MEMORY)`、`mmap_size(268435456)` 256MB），后在 QNAP NAS 容器（cgroup v1）上实证回退：`/proc/1/smaps` 取证 `fast_ship.db` 的内存映射占 186.5MB 进程 RSS——cgroup v1 把映射页计入 `active_file`，`docker stats` 不扣减。关闭 `mmap_size` 可消除数据库文件的进程映射 RSS（普通文件读写仍会由内核按需使用文件页缓存，但更易被内核回收）。**延迟代价实测**（`internal/repository` 的 10k issue 夹具，同一台机器交替复跑）：关掉 mmap 后首屏/深页列表 p50 0.6–1.0ms、FTS 40–50ms，与开 mmap 时同量级；`cache_size` 2MB 与 16MB、`temp_store` FILE 与 MEMORY 之间的差异落在机器负载漂移内（同一变体复跑可差 2 倍），没有可复现的系统性回退。**风险形态**：大库深分页/全表排序走磁盘临时文件时可能变慢，若临时目录只读或空间不足，大查询溢写会直接报错而非仅变慢（受影响的是 `updated_asc`、深页 `OFFSET`、大项目的 `ListFilterOptionSources DISTINCT` 这类走 TEMP B-TREE 的查询）。若需要针对大库提速，可定向回调 `cache_size`（如 `-8000`）；回调 `mmap_size` 前先确认部署环境不是内存受限的 cgroup v1 容器。三条都是 DSN 级配置，无需数据迁移，改完重启即生效。判定线：常驻 RSS 逼近部署内存上限、或日志出现 `SQLITE_NOMEM` 时回退。

测试侧不是全量单连接，按需要显式声明：`router` 公共测试库（`setupRouterTestEnvMaybeLogs`）与 `service` 的机器人测试、序号/单连接回归测试都调 `SetMaxOpenConns(1)`；`service` 的通用 `setupTestServices` 仍是默认连接池。共享缓存内存库放开多连接时，两个并发短事务各自持读锁再升写锁会直接返回 `SQLITE_DEADLOCK`（extended 6），`busy_timeout` 等不到持锁方提交，机器人主线/worker/决定并发就会随机 500——所以从机器人侧起测试的库必须跟随生产纪律。

## 硬性规则：事务闭包内只能用事务句柄

`SetMaxOpenConns(1)` 意味着全局只有一条连接。`Transaction(func(tx) {...})` 会借走这唯一的连接开事务；闭包内再调用任何走池根的方法（`r.db`/`s.db`/`repo` 的非 Tx 方法），等于向空池借第二条连接——`database/sql.(*DB).conn` 的借连接等待**没有超时**，`busy_timeout` 只覆盖 SQLite 锁等待，管不到池级等待。结果是 goroutine 永久挂起、事务永不提交，此后所有查库请求排队，**服务整体冻结**（INT-97 生产事故）。

因此：

- 事务闭包内只允许：事务句柄本身（`tx.X` / `txRepo.X`）、实参显式传事务句柄的调用（`repo.SaveTx(tx, ...)`、`s.emitIssueEventTx(tx, ...)`）。`XxxTx` 命名不构成放行理由——不收句柄的 `XxxTx`（如 `UploadRunTx`）是自己开事务的方法，闭包内调用同样自锁。
- 禁止在闭包内再经事务发起方句柄调用：`db.Transaction(func(tx){ db.Exec(...) })` 里的 `db.Exec` 就是向池根借第二条连接。
- 事务里需要的数据（如项目归属人）在**进事务前**查好传入，参考 `issue_mirror.go` `upsertGitHubIssue` 的 `ownerID` 解析。
- 禁止把 `x.db` 池根句柄作为实参传进闭包内调用。
- 读-改-写类取值（如 `MAX+1` 取号、`NextSequenceNumberTx`）必须与写入在同一事务内走 tx 句柄：单连接让事务整体串行，取号放事务外会让并发方读到同一快照、撞唯一索引（INT-96）。取号同事务只保证序号唯一，不保证同键实体唯一——并发首见同一实体（如同一 `github_issue_id`）仍需在事务内复核身份再决定走创建还是更新，参考 `issue_mirror.go` `upsertGitHubIssue`。
- 守护：`service` 包的 `TestTransactionClosuresOnlyUseTxHandles` 用 AST 扫描全部事务闭包，随 `go test ./...` 运行；回归用例见 `single_conn_pool_test.go`（单连接池 + goroutine 超时断言）。已知盲区：把 `r.db` 赋给局部变量再调用、`Transaction(fc)` 委托形态的闭包体——写这两类代码时须人工核对本规则。

Fast Ship 自身日志（INT-94）不在本库：独立 SQLite 文件 `logging.self_log_path`，见 `docs/internal/self-logs.md`。

## Issue 排序派生列 sort_number

列表 ORDER BY 的决胜键曾经是跨表表达式 `CASE WHEN source='github' AND gh.number IS NOT NULL THEN gh.number ELSE sequence_number END`——任何 issues 单表索引都无法覆盖，SQLite 只能全量 TEMP B-TREE 排序（万级夹具首屏 ~11-15ms，EXPLAIN 见 `docs/internal/issue-list-sql-pushdown.md`）。它已收敛为同表派生列 `issues.sort_number`（`model.Issue.SortNumber`，只读字段 `->`，GORM 不写、唯一写方是触发器）：

- `repository.DropIssueSortNumberTriggers` 在 `runBootMigrations` 中 `repairLegacyForeignKeys` / `AutoMigrate` 之前显式卸载五条跨表触发器：SQLite 重建表时先 `DROP` 原表再 `RENAME` 临时表，若另一张表上仍挂着引用已删表的触发器，`RENAME` 的 schema 校验会直接报错。迁移收尾再由 `repository.EnsureIssueSortNumberSchema` 重装并幂等回填漂移行；触发器定义按 sqlite_master 原文比对，漂移即重建（与 Issue FTS 同一收敛机制）。语义逐位等价旧 CASE：meta 缺行/number NULL 回落 sequence_number，number=0 落 0，重绑 issue_id 双侧重算，等值同步 upsert 短路不重写，回写不动 updated_at。
- 排序键变化后，`(project_id, [state,] updated_at DESC, sort_number DESC, sequence_number DESC)` 复合索引完整覆盖默认 `updated_desc`（含仅 state 筛选）的 ORDER BY，首屏 LIMIT 提前终止；`created_desc`/`*_asc` 仍走排序器。
- 修改 `issue_github_meta` 的 number/issue_id 或 issues 的 source/sequence_number 的写入必须继续走 SQL（触发器自动维护）；若未来新增绕开 SQL 的写入路径（不可能经 gorm——字段只读），须回填收敛。

## Dashboard 扫描方向锁定

SQLite 无 ANALYZE（全局 ANALYZE 会回退部分 joined 查询计划，已否决），内连接的表序由启发式估算，可能翻到全局驱动（如 GetFlowIssueStats 曾翻到 issues 全表驱动、跨用户膨胀）。dashboard 聚合里需要锁定方向的查询用 `CROSS JOIN`（语义即 INNER JOIN，仅禁止重排）写明扫描方向：从 projects(user_id 索引) 出发的（GetFlowIssueStats、GetDailyCreatedCounts、CountUnmergedPRIssues），与从 meta 的 completed_at 部分索引发车的（GetDailyResolvedCounts、GetCycleTimeSamples，窗口 30 天只触窗口内完成行）。适用边界：meta 驱动面向单租户/小规模自托管部署（30 天窗口远小于历史全量）；若未来演变为多租户共享库且存在大量他户近期完成记录，小账号的这两条查询应重新评估是否切回 projects 驱动。行为等价性有测试锁定（dashboard_perf_test.go 逐条 EXPLAIN QUERY PLAN）。

## 外键约定

**所有外键都必须 `ON DELETE CASCADE`。** DSN 全局开启 `_pragma=foreign_keys(1)`，删除父行由数据库级联清理子行，业务代码不手动删子表。

**唯一的例外：projects → user_github_tokens 的两个引用列（`public_github_token_id` / `code_github_token_id`）不建外键。** 原因有二：建 FK 会在删用户时与 users 的 CASCADE 冲突（同一 Token 被多项目引用时数据库无从级联）；且 CASCADE 删 Token 会连带删引用它的项目行。引用一致性由应用层保证——引用必须属于当前用户（40420），被引用禁止删除（40913），删项目不删 Token。

另一类无外键的是**探测缓存表**：`bot_model_windows`（INT-115）按「规范化 API 地址 + 模型名」缓存模型窗口元数据，不指向任何 bot——多个机器人可共享同一上游，地址或模型变化后旧行自然失效（键不同），不随机器人删除级联，过期数据只影响一次多余的探测，不值得为其建引用关系。`context_window=0` 的行是探测失败的负缓存标记（`source="detect_failed"`，TTL 10 分钟，区别于成功行的 24 小时），能力解析只认 >0 的值，标记行只用于期内免白探。

同样**有意对 bots/schedule_tasks 不建外键**的是按天花费汇总表（INT-164）：`bot_usage_daily` 与 `bot_usage_rollup_days` 的历史价值恰好在明细被级联清理之后——机器人删除前由 `Delete` 把全部日期（含今天的部分快照）汇总落盘，汇总行的 `bot_name`/`task_name` 是写入时快照。两张表只随 `users` 删除级联。`bot_schedule_task_names` 是任务名墓碑表：任务删除时把名字落这里（快照行本身可被替换/清空重建，活名也随删除消失），重算时经它取回已删任务名；只对任务删除路径写入，bot 删除事务内按 bot_id 顺手清理（不建级联外键）。其 (bot_id,date,kind,schedule_task_id) 唯一性不能靠普通复合 UNIQUE（SQLite 把 NULL 视为互不相同），用两条部分唯一索引分别覆盖 task_id 为空/非空两种形态；`bot_budgets` 的「目标二选一」同模式（check 约束 `(bot_id IS NOT NULL) != (schedule_task_id IS NOT NULL)` + 两条部分唯一索引），预算本身随目标删除级联清理是对的（已删 bot 不再有花费，历史告警留在通知里）。

GORM 的坑：同一关联在 has-many/has-one（父侧）与 belongs-to（子侧）双侧声明时，生成的外键只取**父侧**字段的 `constraint` tag，belongs-to 侧写了也不生效。因此：

- 双侧声明：两侧都写 `constraint:OnDelete:CASCADE`（如 `Issue.Comments` + `IssueComment.Issue`）。
- 只声明 belongs-to 一侧：约束即生效，无需在父模型声明 has-many。
- 防回归靠 `TestAutoMigrate_AllForeignKeysCascade`（cmd/server）：新建库遍历 `PRAGMA foreign_key_list`，断言全库外键都是 CASCADE，例外须进白名单并注明理由。
- GORM 默认命名策略会把 `PublicGitHubTokenID` 蛇形化成 `public_git_hub_token_id`；需要特定列名时在模型上显式写 `gorm:"column:..."`（projects 的两个引用列即如此）。

## 项目搁置列（INT-165）

`projects` 新增 `shelved_at` / `shelved_until` 两列（TIMESTAMP，nullable，存量行 NULL），由 AutoMigrate 补齐、无回填。「搁置中」= `shelved_at` 非 NULL 且（`shelved_until` 为 NULL 即无限期，或截止未到）；**到期自动恢复没有定时任务**——读取侧按查询时刻判定，截止一过即视为未搁置。

同一口径的两处投影，改动判定必须同步修改：`model.Project.IsShelved(now)` 与 repository 层的等价 SQL 条件 `projectNotShelvedSQL`（`shelved_at IS NULL OR (shelved_until IS NOT NULL AND shelved_until <= now)`，dashboard 三条聚合查询与 fs_project list 的默认过滤用它）。时间列按 UTC 写入，驱动（glebarez）的存储格式与绑定参数格式一致，TEXT 比较即时间序。搁置不拦截任何读写，只影响聚合与挑选面（dashboard、推荐汇总、fs_project list）；写入走 `ProjectRepository.Shelve/Unshelve`（只动搁置三列），不走带审查联动副作用的 `Update`。

## 启动迁移顺序

main.go 依次：

1. `dropLegacyLogTables`：删旧版日志表。
2. `repairLegacyForeignKeys`：存量库外键纠偏，**必须在 AutoMigrate 之前**。AutoMigrate 发现缺失外键会隐式整表重建（SQLite 不支持 `ALTER TABLE ADD CONSTRAINT`），悬空行还在就直接失败；先清行再重建，AutoMigrate 才会把各表视为已合规而跳过。
3. `db.AutoMigrate(autoMigrateModels...)`。
4. 手工索引（`CREATE INDEX IF NOT EXISTS`）：放在纠偏与 AutoMigrate 之后，保证落在最终表上；表被重建时旧索引随旧表删除，这里的 `IF NOT EXISTS` 会重新创建。
5. 各数据回填/收尾迁移（`migrateUserRoles`、`migrateProjectGitHubTokens`、`backfillIssueSourceModel` 等）。

INT-129 新增两处：

- `migrateUserRoles`（AutoMigrate 与手工索引之后）：`users.role` 列由 AutoMigrate 补齐（存量行落默认 `member`），
  存量部署因此可能一个 admin 都没有；把 `created_at` 最早的用户提为 admin，幂等。
- `migrateDropIntegrations`（B 轮）：INT-119 的用户级 `integrations` 表整表 `DROP`（本仓库部署从未有人配置过）。
  表里还有行时**拒绝启动**，要求设 `FAST_SHIP_DROP_USER_INTEGRATIONS=1` 才删：一套部署只能有一个
  App 身份，多个用户各配一个时该选谁属于产品决策，升级不替用户挑；确认后重新配置的量级就是
  「在 GitHub 上创建 App」点一下。模型与手工索引同步删除，不交给 AutoMigrate。

纠偏失败回滚事务后 `log.Fatalf` 退出——宁可起不来也不带错跑，与其他迁移一致。

## repairLegacyForeignKeys（cmd/server/foreign_keys.go）

每次启动用 `PRAGMA foreign_key_list` 比对各子表的实际外键与期望集（列、父表、父列、CASCADE），不符合才重建，修过即永不再触发，不引入版本表。

需要重建时流程：

1. `VACUUM INTO '<db>.bak-<UTC时间>'` 备份一次（不是每表一份），不自动删除。
2. 单事务内、外键检查保持开启，逐表：
   - `DELETE` 掉指向不存在父行的悬空行（`NOT EXISTS` 逐外键 OR），删除数量写日志；
   - `ALTER TABLE` 改名旧表，删掉其占用名字的手写索引（`sqlite_autoindex` 随表走）；
   - `Migrator().CreateTable(模型)` 建带正确外键与模型索引的新表；
   - `INSERT INTO 新表 (共有列) SELECT 共有列 FROM 旧表`，再 `DROP` 旧表。

事务回滚则数据不变直接退出；恢复手段是回退上一版镜像 + 备份文件。

新增外键到存量子表时一律走这套机制：给模型补 belongs-to 字段、把期望外键加进 `legacyFKTables`，不要指望 AutoMigrate 自己处理悬空行。

## 读库随请求 ctx 取消的口径（INT-187）

`SetMaxOpenConns(1)` + `busy_timeout` 只覆盖 SQLite 锁等待，借连接排队（池级等待）没有随请求取消的上限——客户端已断开的读库请求仍会无限排下去。口径拍板为**只对热点端点启用**「随请求 ctx 取消」：不做全应用统一迁移，不改连接池大小与 busy_timeout，不批量给其余仓库方法补 ctx；写库路径一律不带 ctx（已付出的写动作不随浏览器断开丢弃，与全站其余端点同口径）；新写的仓库方法默认接受 ctx。

统一入口三层：仓库 `WithContext(ctx)` 返回绑定 ctx 的浅视图（nil 接收者/nil ctx 原样返回，方法集不变）；service `IssueService.withRepos(ctx)` 浅拷贝出带 ctx 视图的服务（issue/project/internalMeta/githubRepoLabel/readState/pullRequest/forgeIntegration 七仓 + credentials 与 shipHookService 内嵌的仓库，nil ctx 退化 Background）；`loadStoreErr(err)` 统一归类——ctx 错误（Canceled/DeadlineExceeded）折成 `[50000] 读取超时，请稍后重试` 并经 `errs.Wrap` 保留错误链（调用方与测试仍能 `errors.Is` 到原始 ctx 错误），其余按 `ErrInternal`。`gorm.ErrRecordNotFound → 404 类` 的判断保持在归类之前。

已迁热点：issue 列表与计数（`List`/`CountIssues`，归属校验 + 全部分页读库）；批量关闭的前置读库（`BatchCloseDoneIssues` 的项目查找与 done 列表，关闭事务/GitHub PATCH 照旧不入此视图）；关联 PR sync 的阶段 1 前置读库（`SyncIssuePullRequests`，独立 30s 预算 `pullRequestSyncResolveTimeout`，拉取与写回不动）；OAuth `refresh_token` 换发路径（INT-251：入口 10s 预算派生 ctx，严格部署配置读 `GetContext` 与事务连接等待/重试退避都随该 ctx 取消——是「等待连接期间取消不回写」的特例，写库仍只在 ctx 存活时执行，语义见 docs/internal/oauth-mcp.md「刷新预算与取消语义」）。

基线核对（2026-11-06，/api/self-logs 近 30 天 WARN+）：无读库超时/排队症状，仅 github 模块 2 条对 GitHub 的 HTTP 超时——故只迁热点，不做全应用迁移；后续出现读库超时告警时再按同一机制扩清单。
