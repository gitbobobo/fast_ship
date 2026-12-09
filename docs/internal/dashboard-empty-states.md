# 仪表盘与图表空状态

`/dashboard` 与 bot 用量页共用 `web/src/components/dashboard/metric-chart.tsx`。这里的约定是 INT-151 定下的：空数据时不要把「没有数据」画成一张有刻度的图，也不要用看起来可点、实际不可点的元素。

## 页面布局（INT-250 起）

xl 断点两栏（`grid items-start gap-8 xl:grid-cols-2`，两列都是普通文档流、不强行等高）：

- 左列：KPI 三卡 → 流转效率卡 → 开放问题柱图 → 每日已解决面积图。
- 右列：代码规模卡 → 代码变更卡。
- 窄屏单列，按 DOM 顺序（KPI → 流转效率 → 图表 → 代码规模 → 代码变更）。
- Hero 只剩日期行与问候语（「早上好，查看今日项目概况」）。问候语不依赖数据可用性：加载/失败也照常显示，绝不把旧数字拼进句子。原「近 30 天解决 N 个问题，M 件事等你处理」摘要句随「待我处理」区一起删除（INT-250）。

## 数据形状

`GET /api/dashboard/overview`（`server/internal/service/dashboard.go`）按登录用户聚合：

- `open_issues_by_project`：该用户的**全部项目**（`repository/dashboard.go` 从 `projects` 出发 `LEFT JOIN issues`），没有开启问题的项目计数为 `0`，后端已按 `open_issue_count` 降序排好。所以**空数组 ⟺ 没有项目**，有项目时最低也会返回 `0` 行。
- `daily_resolved`：固定 30 条（含 0 值日期），按 `issue_internal_meta.completed_at` 分日聚合，**不再按项目拆分**（无 `projects` 字段）。近 30 天没有完成记录时 30 条全是 0；更早完成的问题不计入这个窗口。
- `flow`：流转效率块（INT-235 阶段二），带可省略 `complete`（仅 false 返回）。`todo_count`/`in_progress_count` 按 workflow_status 分桶，开启未完成与分桶口径唯一出处见 `server/internal/repository/workflow_census.go`，**恒等式 todo+in_progress == Σopen_issue_count**；`daily_created` 与 `daily_resolved` 共用同一 UTC 窗口（固定 30 条），**只统计 `source='internal'`**——GitHub 同步 issue 关闭时不写 completed_at，混算会把积压趋势系统性画成增长（裁决采纳）。`cycle_time_by_project` ≤5 条（零时长行剔除、中位数 Go 内算、按 completed_count 降序+项目名升序），**恒等式 Σcompleted_count ≤ Σdaily_resolved**；`backlog_age` 三档与待办分桶同口径，**恒等式三档之和 == todo+in_progress == Σopen_issue_count**。任一子查询失败整块 `complete=false`、计数清零但结构完整。
- `code_scale`（INT-250）：「代码规模」卡读侧，按 repo_key（`<集成>/<owner>/<repo>` 小写）去重的行数统计。`total_code_lines` = 各 ready 仓库代码行合计（**仅代码行，不含注释与空行**，每库只算一次）；`repos[]` 含 `project_ids`/`project_names`（引用它的未搁置项目，项目名升序）、`code_lines`、`languages[]`（按 code 降序，含 code/comment/blank/files）、`status`（pending/cloning/ready/failed/too_large）与 `error`（非 ready 时的中文原因）。**`repos` 按 code_lines 降序**；`status≠ready` 的行 `code_lines` 恒为 0，不是真实读数。块级 `complete=false` = 该块查询失败降级，结构完整但数字是清零占位。
- `code_changes`（INT-250）：「代码变更」卡读侧，近 30 天（UTC 日，含今天）默认分支主线的逐文件增删**物理行**（含注释与空行）。`projects[]` = 全部未搁置项目，含未绑定/无法采集的项：`repo_key` 缺失时该项不可选，`unavailable_reason` 给中文原因；`repos[]` 按仓库去重，每条带固定 30 条的 `daily[]`（缺日补 0）。**恒等式：共用仓库的项目在「全部」合计里只算一次**（repos 已按 repo_key 去重）。块级 `complete=false` 同上。

## 代码规模卡（INT-250）

- 挂载门禁与其余卡片一致：`unavailable = isLoading || isError` 时页面不渲染（不显示缓存旧值）；块级 `complete === false` 显示「暂不可用」，卡头总量与仓库行一并不渲染——降级返回里的数字是清零占位。
- 卡头总量只在 `complete !== false && total_code_lines > 0` 时显示药丸「N 行」；副标题标口径「按代码库去重 · 仅代码行（不含注释与空行）」，与代码变更卡的物理行口径区分。
- 每行 = 项目名主行 + `owner/repo` 小字 + 代码行数（千分位）。多个项目共用一个仓库时只出现一行，项目名「、」连接并截断。
- 展示顺序 = code_lines 降序（后端契约 + 前端同键重排，展示顺序是本卡不变量，不依赖传输顺序）；超过 10 行折叠成一行**不可点**的「其他 N 个代码库」——折叠行没有对应的真实入口。
- 语言占比条：条宽本身按该仓行数占**当前最大仓**的比例画（外轨留淡色作对照，最大仓满宽），内部再按语言分段；行数差要看得出来，两根等长的条形会让人误以为体量相当。前 3 语言各占一段固定色（blue/emerald/amber），其余语言合并进「其他」中性段；条段与图例小圆点逐一同色。占比整数百分比，非零但四舍五入到 0% 时显示 `<1%`，别把小语言画没了。
- 点开展开全部语言明细（code/comment/blank/files 逐语言一行）：用真实 `<button aria-expanded>`（键盘可达），不用伪装成文字的灰字。只有 ready 且有语言统计的行才有展开入口。
- `status !== "ready"` 的行**只给状态徽章、不出数字**（0 是占位不是读数）：徽章 = 警示图标 + 状态短句（尚未采集/采集中/采集失败/仓库过大），**不铺 git 原文**（原文常带克隆地址与端口，界面读不成句）；完整原因进 `title` 与 `aria-label`（`采集失败：<原因>`）。失败不只靠颜色表达，图标 + 文字一起说。
- 空态：「暂无已绑定代码仓的项目」（用户没有任何绑定代码仓的未搁置项目，repos 为空）。

## 代码变更卡（INT-250）

- 同样的挂载门禁与块级降级约定：`complete === false` 显示「暂不可用」，下拉、卡头合计与图表一并不渲染。
- 卡头右侧两行：合计「+X / −Y」（新增绿、删除红）与日均。零不带正负号：某一侧为 0 时写 `0`，日均只拼非零那一侧（不出现 `−0` / `−0.0`）。合计只在当前序列有行时渲染——选中一个没有可用序列的仓库时不出「0 / 0」。全零窗口时日均整段隐藏，避免暗示「在变差」。副标题标口径「近 30 天 · 物理行（含注释与空行） · UTC 日」，与代码规模卡的代码行口径对照。
- 项目下拉（`OptionSelect`，默认「全部」）：`projects[]` 里 `repo_key` 缺失的项 disabled，下拉项行尾以小字注明 `unavailable_reason`；共用同一 `repo_key` 的项目选中后数据相同（按 repo_key 映射到序列）。「全部」按 repo_key 去重合计（repos 契约上已去重，前端归并一次保证恒等式不依赖载荷形态）。`repos` 为空（没有任何绑定代码仓的项目）时不渲染下拉——只剩一个空「全部」的控件是死控件。
- 「全部」只合计 ready 仓库：有仓库未采集成功时，图上方明说「N 个代码库中 M 个采集失败，未计入合计」，否则读者会以为合计涵盖了全部仓库。
- 柱图（卡内自绘 SVG，不改动 `metric-chart.tsx` 的既有行为）：近 30 天 UTC 每日柱，新增向上（绿）、删除向下（红），零线分界；**两侧共享同一 px/行比例尺**才能横向对比，零线位置按两侧最大值比例分。两侧极值各画一条带数值的虚线网格作量级参照，零线处标 `0` 刻度；某一侧全为 0 时那一侧的网格与标签不画（否则出现「−0」）；极值标签用真实最大值而非取整刻度，柱顶与刻度才对得上。零值日不画柱（与现有 columns 变体一致）。空状态（无数据或全零）按三种空分别说话：没有绑定代码仓的项目 →「暂无已绑定代码仓的项目」；选中的项目没有可用序列（未绑定，或绑定被摘掉后选中值还留着）→「该项目当前没有可用的采集数据」；否则「近 30 天暂无代码变更」。下拉里采集没成功的项目本就被 disable（后端只给 ready 仓库的 `repo_key`），选不到它们，所以空图不需要第四种说法。空状态不画零线——零线会让人误读成「有数据但都是 0」；空态高度收到 120px，不在卡内拉出一大片留白。
- 横轴日期从最后一个点按固定步长往前取，最后一个日期永远在最后一个点正下方；取法与 metric-chart 一致，但刻意在本卡内实现，保持 `metric-chart.tsx` 零改动（bot 用量页与「每日已解决」图依赖它）。

## 空状态约定

- 图表判定为空时**不渲染坐标轴、网格、曲线与点**，只渲染一处居中的次要文字（`ChartEmptyState`）。空状态不叠在图上，也不伪造数据点。
- 空状态可以带一个真实入口 `emptyAction`，由页面传入；入口用 `Button render={<Link/>}`（如「去创建项目」→ `/projects`），不要用带边框的虚线胶囊伪装成按钮。
- 柱状图只在 `points.length === 0` 时算空：有项目但开启问题都清零时保留项目行和 `0`，读者仍能看到项目本身。值为 0 的行只画空轨道，不画填充段（短灰条会被误读成「有少量进度」）。
- 柱状图前端只显示 Top 10（`maxRows`），其余折叠为一行不可点的「其他 N 个项目共 M 条」（`collapsedLabel` 由页面生成）。数据行带 `href` 时整行渲染为链接——开放问题图跳 `/projects/<id>/issues?state=open`；折叠行没有对应的真实入口，不可点。
- 行跳转口径：柱图行值是 `open_issue_count`（不含 `workflow=done` 的问题），而 `/issues?state=open` 列表的过滤口径可能略有出入，数字对不上是预期内的。
- 柱图副标题显示「N 个项目有开启问题」（`open_issue_count > 0` 的项目数），不再是泛泛的描述文案。
- 面积图在 `points.length === 0` 或窗口内最大值 `0` 时算空。图表转为空状态时不要渲染 tooltip：数据可能在悬浮过程中被刷新成全零，`hoveredIndex` 仍在，浮层会留在空状态上。
- 面积图只画总量：页面把当日总数作为单一系列（id `total`）传入 `MetricChartSeriesPoint`，并传 `colorIndex={1}` 指定第 1 颜色槽（绿）——与流转效率卡「已解决」同色，全页「已解决」统一绿；`colorIndex` 只对单系列图生效，多系列图忽略（bot 用量页不受影响）。series 堆叠渲染路径与 `MetricChartLegend` 仍被 bot 用量页（`variant="columns"`）使用，不要删。
- 概览请求失败（`isError`）时不要把「没有数据」当成「没有项目」：页面顶部显示可重试的错误条，图表位置只显示「数据加载失败」，不显示空状态文案与「去创建项目」入口，KPI 显示 `—`。
- 失败时可能仍有上一次成功的 `data`（TanStack Query 在 refetch 失败时保留缓存，`isLoading` 为 false、`isError` 为 true）。所有数字与趋势展示必须用同一个条件 `unavailable = isLoading || isError`：卡片的「总计 N」、右上角「日均 x.x」、KPI 数值与色调、右列两卡一起隐藏或显示 `—`，不能只盖住其中几处。
- KPI 三卡中仅「已配置项目」可点（`Link` → `/projects`），其余两张不带链接；不要给看起来可点的元素留假入口。
- 卡片右上角只显示「日均 x.x」读数，**不显示涨跌方向图标**；近 30 天没有已解决数据时整段隐藏，避免在空状态下暗示「在变差」。旧的底部统计条（最高日解决/日均解决/活跃项目/问题总量）已随 INT-235 删除，不要恢复。
- 图表卡标题「每日已解决」+ 副标题「近 30 天 · UTC 日」，与 KPI 卡标题「近 30 天已解决」区分（视觉 round1 V7）。
- KPI 卡 tone 色（amber/emerald）只上数值与图标；标签行固定中性色 `text-gray-700 dark:text-gray-300`，不要继承 tone 色再加 `opacity-70`——浅色底上对比度只有 ~2.7–3.0:1，不达标（视觉 round1 V4）。
- 不要恢复旧的「日均是否达到最大值一半」判断，也不要用「最近 7 天 vs 前 7 天」做方向判断：序列最后一格是尚未结束的 UTC 当天，最近窗口天然少一天，平稳吞吐也会被判成下降。真要做周期对比，得先用两个**已结束**的窗口，并补上对应文案。
- 日均大于 0 且小于 `0.1` 时显示 `<0.1`；日均等于 0（窗口内没有已解决记录）时仍显示 `0.0`。直接 `toFixed(1)` 会把 1 条/30 天渲染成 `0.0`，看起来像没有数据。
- 「近 30 天已解决」KPI 卡带 7 天 sparkline（`daily_resolved` 尾 7 天）：最后一格是尚未结束的 UTC 当天，**仅展示不判断方向**；全零不画（避免噪音）。其它 KPI 卡不带迷你趋势。svg 用比例 viewBox（宽 100）+ `preserveAspectRatio="none"` 横向撑满卡片内容宽度，线下铺同色淡面积（fill currentColor opacity 0.12）表达趋势带，描边 `non-scaling-stroke` 防拉伸变粗，不画点（非等比拉伸会把圆点压变形）（视觉 round1 V3）；线下带极小字「近 7 天」（round4 X5），与卡标题「近 30 天」区分口径。
- 流转效率卡与右列两张新卡全部受 `unavailable` 约束：加载/失败时不渲染（不是显示旧值）；块级 `complete=false` 时显示「暂不可用」（`panel-bits.tsx` 的 `SectionUnavailable`），且**零值徽章/图表/分布条一并不渲染**——降级返回里的 0 是清零占位，不是真实读数。
- 流转效率卡的「新建 vs 已解决」是**叠加折线**（round4 X1：`stacked={false}`）——新建/已解决是两个独立流量，不是可加分量。两条线各自 y=自身值（新建细虚线、已解决实线），y 轴按各系列值的最大者缩放，tooltip 不报「总计」，线末直接标数值（round4 X3）。图上方用 `MetricChartLegend` 标注两条序列（与 bot 用量页共用组件，W1）；图表转空状态（全零）或降级时图例一并不渲染，单序列的「每日已解决」图不用图例。积压年龄分布条三段宽度即占比，配色 emerald/amber/red 500 系，标签前小圆点与条段逐档同色、无值档也保留作图例（W4）；总开启数为 0 时显示文案不画条。完成周期显示自适应单位（W3）：<1 小时「<1 小时」、不足一天「N 小时」、≥1 天「N 天」一位小数，样本计数带名词「N 个问题」。
- 流转效率卡右上角「待办 N · 进行中 M」是纯文本元信息（`text-[11px] text-muted-foreground`，W5），与「日均 x.x」同款，不用药丸底色。

## 纵轴刻度

取整阶梯：最大值不超过 2 时只分两档（`tickIntervals = 2`），其余分四档；`tickStep = max(ceil(maxTotal / tickIntervals), 1)`、`chartMax = tickStep * tickIntervals`。于是最大值为 1/2 时刻度是 `0/1/2`（峰值至少占图高一半），最大值 5/7 时是 `0/2/4/6/8`，最大值 1000 时是 `0/250/500/750/1000`。直接用 `max(maxTotal, 1)` 会在最大值很小时产生 `1、1、1、0、0` 这种重复刻度，也会让峰值只占四分之一高。刻度文字用 `text-[11px]` 与 `fill-muted-foreground`。金额这类小数数据改用能覆盖量级的最小 1/2/5×10^n 步长。

横轴日期从**最后一个点**按固定步长往前取（`stride = max(ceil(last / 6), 1)`），相邻标签间隔恒定，最后一个日期永远在最后一个点正下方；首点因此可能没有标签（30 个点时是索引 4/9/14/19/24/29），不要为了补首点而在中间插一个不均匀的间隔，也不要按 `round(last * i / (count - 1))` 均分。这是按点数的近似，不保证极窄容器（约 300px 以下）里 6 个 `MM-DD` 都不重叠；真要在窄屏用，再根据实测宽度减少刻度数。

图表的坐标系用**实测宽度**（`ResizeObserver` 取容器宽度，`viewBox` 与该宽度一致，1:1 像素）。不要改回固定 `720x220` 的 viewBox：那会把整个图（包括坐标轴文字）等比缩小，纵轴数字实际只剩 ~8.7px，横轴日期与数据点也会错位。横轴日期直接画在 SVG 内、和数据点共用同一套 x 坐标，所以「最后一个日期」永远落在最后一个点正下方。面积/折线变体的末点 x 额外内收 12px（`AREA_END_INSET`）；columns 变体按槽位居中、本就内收，坐标计算零变化（bot 用量页不受影响）。

area 变体可传 `lastPointLabel`（round4 X7）：末刻度并入该小字（如「05-30·今日」），标出最后一格是当天；columns 变体忽略该 prop，空态连 svg 都不渲染、自然不画。

代码变更卡的正负分列柱图不受上述纵轴阶梯约束（零线分界、两侧各一条极值网格），但横轴取步长与实测宽度两条约定相同。

## 测试

- `web/src/components/dashboard/metric-chart.test.tsx`：空状态、全零项目行（含不画填充段）、带 `href` 的行渲染为链接、`maxRows`+`collapsedLabel` 折叠行不可点、窗口全零、最大值 1/2 与 5 时的刻度阶梯。
- `web/src/routes/__tests__/dashboard-page.test.tsx`（INT-250 起）：页面编排——右列代码规模→代码变更顺序、左列 KPI→流转效率→图表顺序、Hero 问候语恒显示且无「N 件事等你处理」摘要句；两卡在 overview 加载/失败时不渲染（含缓存旧值场景）、块级降级显示「暂不可用」且不出旧值/清零数字、两卡空态（无绑定代码仓项目/全零变更窗口）、页面内项目下拉切换后卡头合计更新；既有柱图 Top 10 折叠与行 href、KPI 链接、空数据单空状态、日均 `<0.1`、错误条可重试等断言保留。
- `web/src/components/dashboard/code-scale-card.test.tsx`：卡头总量千分位、行渲染（项目名/owner-repo/行数）、共用仓库合并一行、>10 折叠「其他 N 个代码库」不可点、占比条「其他」合并与 `<1%`、条宽按最大仓比例、非 ready 只出状态徽章（原因进 title/aria-label）、状态兜底文案、展开语言明细（aria-expanded 切换）、`complete=false` 暂不可用、空态。
- `web/src/components/dashboard/code-changes-card.test.tsx`：卡头合计与日均及口径标注、柱图上下分列共享比例尺且零值日不画、下拉默认「全部」与禁用项原因、按项目切换数据、共用 repo_key 数据相同、「全部」去重合计、零不带正负号（不写 −0 / −0.0）、不 ready 仓库明示「未计入合计」、无代码库序列不渲染死下拉、全零转空态且日均隐藏、`complete=false` 暂不可用。
- 后端读侧与采集侧的恒等式与降级测试在 `server/**`（由后端实施者维护，见 `docs/internal/code-repo-stats.md`）。
- 网格：`MetricChart` 的 tooltip 在图表转为空状态时必须消失（悬浮中数据可能被刷新成全零）。
