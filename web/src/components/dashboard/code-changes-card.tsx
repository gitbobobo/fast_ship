import { useMemo, useRef, useState } from "react";
import { GitCommitHorizontal } from "lucide-react";
import { Card, CardContent } from "@/components/ui/card";
import {
  OptionSelect,
  type OptionSelectOption,
} from "@/components/ui/option-select";
import { SectionUnavailable } from "@/components/dashboard/panel-bits";
import { useChartWidth } from "@/components/dashboard/metric-chart";
import type { components } from "@/types/api.gen";

type CodeChangesBlock = components["schemas"]["DashboardCodeChanges"];
type CodeChangeProject = components["schemas"]["DashboardCodeChangeProject"];
type CodeChangesRepo = components["schemas"]["DashboardCodeChangesRepo"];
type DailyChange = components["schemas"]["DashboardDailyFileChange"];

/** 「全部」选项的哨兵值：项目 id 不会是它，切换回来不必特判 null。 */
const ALL_VALUE = "__all__";

/** 千分位分组，与代码规模卡共用同一数字观感。 */
export function formatLines(value: number) {
  return value.toLocaleString("zh-CN");
}

/** 日均一位小数；>0 但 <0.1 显示 <0.1，别把「有变化」渲染成 0.0。 */
function formatAvg(value: number) {
  if (value > 0 && value < 0.1) return "<0.1";
  return value.toFixed(1);
}

/** 零不带正负号：+0 / −0 会被读成负零或数据异常。 */
function formatSigned(value: number, sign: "+" | "−") {
  if (value === 0) return "0";
  return `${sign}${formatLines(value)}`;
}

/**
 * 「代码变更」卡（INT-250）：近 30 天（UTC 日）默认分支主线逐日增删物理行
 * （含注释与空行）。纯展示，数据由页面装配；加载/失败时页面不挂载本卡，
 * 块级 complete=false 显示「暂不可用」。
 *
 * 选择不变量：项目按 repo_key 映射到序列，共用仓库的项目看到同一份数据；
 * 「全部」按 repo_key 去重合计（repos 本身已按仓库去重）。
 */
export function CodeChangesCard({
  changes,
  projectOrder,
}: {
  changes: CodeChangesBlock;
  /** 项目 id 的顺序（页面按「代码规模」卡行序给出），决定下拉里的排列。 */
  projectOrder?: string[];
}) {
  const [selected, setSelected] = useState<string>(ALL_VALUE);

  // 下拉顺序由页面按「代码规模」卡的行序传进来（行数降序、未采集成功沉底）：
  // 两张卡按位置对照才对得上，而本卡的载荷不带行数，顺序只能由页面装配。
  // 没传时退回项目名，至少是确定的顺序。
  const options = useMemo<OptionSelectOption[]>(() => {
    const ordered = changes.projects.slice();
    if (projectOrder && projectOrder.length > 0) {
      const rank = new Map(projectOrder.map((id, index) => [id, index]));
      ordered.sort(
        (a, b) =>
          (rank.get(a.project_id) ?? Number.MAX_SAFE_INTEGER) -
          (rank.get(b.project_id) ?? Number.MAX_SAFE_INTEGER),
      );
    } else {
      ordered.sort((a, b) => a.project_name.localeCompare(b.project_name, "zh"));
    }
    return [
      { value: ALL_VALUE, label: "全部" },
      ...ordered.map((project) => ({
        value: project.project_id,
        // 禁用项的折叠态不会出现，但 label 带上原因可读性更好
        label: project.unavailable_reason
          ? `${project.project_name}（${project.unavailable_reason}）`
          : project.project_name,
        disabled: !project.repo_key,
        itemLabel: <ProjectOptionLabel project={project} />,
      })),
    ];
  }, [changes.projects, projectOrder]);

  const daily = useMemo(() => {
    // 只喂 ready 仓库：失败/过大/采集中的仓保留着上一轮的旧序列，把它们算
    // 进「全部」会让不可选的仓默默影向合计（下拉里说不可用，图上又算了它）。
    const readyRepos = changes.repos.filter((repo) => repo.status === "ready");
    if (selected === ALL_VALUE) return mergeByRepo(readyRepos);
    const project = changes.projects.find((p) => p.project_id === selected);
    if (!project?.repo_key) return [];
    // 共用仓库的项目命中同一条 repo 序列，数据自然相同
    return (
      readyRepos.find((repo) => repo.repo_key === project.repo_key)?.daily ??
      []
    );
  }, [changes, selected]);

  // 一个 ready 仓库都没有时，「0」不是读数而是空：合计与「暂无变更」都要
  // 区分开，否则从未采集成功的项目看起来像「真的一点没改」。
  const hasReadyRepo = changes.repos.some((repo) => repo.status === "ready");
  const notReadyCount = changes.repos.filter(
    (repo) => repo.status !== "ready",
  ).length;
  // 没有任何代码库序列时，下拉里只剩一个空的「全部」（死控件），不渲染。
  const showPicker = changes.repos.length > 0;
  // 选中的项目可能已经没有可用序列：绑定被摘掉后选项变禁用，选中值却还留着。
  // 空图必须说清是哪种空，不能一律说成「暂无变更」。
  // 后端约束：projects[].repo_key 非空 ⟺ 该仓库采集成功（其余情况给
  // unavailable_reason 且 repo_key 为空），所以这里只按 repo_key 判定。
  const pickedProject =
    selected === ALL_VALUE
      ? null
      : (changes.projects.find((project) => project.project_id === selected) ??
        null);
  const emptyMessage =
    pickedProject && !pickedProject.repo_key
      ? "该项目当前没有可用的采集数据"
      : pickedProject
        ? "近 30 天暂无代码变更"
        : changes.repos.length === 0
          ? "暂无已绑定代码仓的项目"
          : hasReadyRepo
            ? "近 30 天暂无代码变更"
            : // 绑了仓库但一个都没采集成功：说「没绑定」会把人引去重新绑定
              "暂无可用采集数据";

  const totalAdditions = daily.reduce((sum, day) => sum + day.additions, 0);
  const totalDeletions = daily.reduce((sum, day) => sum + day.deletions, 0);
  // 契约固定 30 天窗口；防御空序列时除零
  const dayCount = daily.length || 30;
  const hasChanges = totalAdditions > 0 || totalDeletions > 0;

  return (
    <Card className="overflow-hidden" data-testid="code-changes-card">
      <CardContent className="p-5">
        <div className="mb-4 flex items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2">
              <GitCommitHorizontal className="h-4 w-4 shrink-0 text-muted-foreground" />
              <h3 className="text-sm font-semibold">代码变更</h3>
            </div>
            {/* 与「代码规模」卡（仅代码行）口径不同：这里是物理行 */}
            <p className="text-xs text-muted-foreground">
              近 30 天 · 物理行（含注释与空行） · UTC 日
              {/* 下拉只筛本卡：把当前范围写在副标题里，别让人以为上面的
                  代码规模卡也跟着切了 */}
              {pickedProject ? ` · 当前：${pickedProject.project_name}` : ""}
            </p>
          </div>
          {/* 降级载荷与「无可用采集」的 daily 都是零，合计绝不能当真实读数 */}
          {changes.complete !== false && daily.length > 0 && (
            <div
              className="shrink-0 text-right"
              data-testid="code-changes-totals"
            >
              <div className="text-sm font-semibold tabular-nums">
                <span className="text-emerald-700 dark:text-emerald-400">
                  {formatSigned(totalAdditions, "+")}
                </span>
                <span className="text-muted-foreground"> / </span>
                <span className="text-red-600 dark:text-red-400">
                  {formatSigned(totalDeletions, "−")}
                </span>
              </div>
              {/* 全零窗口不显示日均；单边为零时不写 −0.0 */}
              {hasChanges && (
                <div className="text-[11px] tabular-nums text-muted-foreground">
                  日均
                  {totalAdditions > 0 && ` +${formatAvg(totalAdditions / dayCount)}`}
                  {totalAdditions > 0 && totalDeletions > 0 && " /"}
                  {totalDeletions > 0 && ` −${formatAvg(totalDeletions / dayCount)}`}
                </div>
              )}
            </div>
          )}
        </div>

        {changes.complete === false ? (
          <SectionUnavailable />
        ) : (
          <div className="space-y-4">
            {showPicker && (
              <OptionSelect
                aria-label="选择项目"
                className="max-w-60"
                // 禁用项行尾带原因小字，下拉要比触发按钮宽，别把原因切掉
                contentClassName="min-w-[17rem]"
                value={selected}
                onValueChange={(next) => setSelected(next ?? ALL_VALUE)}
                options={options}
              />
            )}
            {/* 「全部」只合计 ready 仓库：失败仓的旧序列不算，且必须说出来 */}
            {selected === ALL_VALUE && hasReadyRepo && notReadyCount > 0 && (
              <p className="text-[11px] text-muted-foreground">
                {changes.repos.length} 个代码库中 {notReadyCount}{" "}
                个尚未采集成功，未计入合计
              </p>
            )}
            <DivergingColumns daily={daily} emptyMessage={emptyMessage} />
          </div>
        )}
      </CardContent>
    </Card>
  );
}

/** 下拉项：项目名主行，不可采集的原因以小字缀在行尾（过长则截断，全文进 title）。 */
function ProjectOptionLabel({ project }: { project: CodeChangeProject }) {
  return (
    <span className="flex w-full min-w-0 items-center justify-between gap-2">
      <span className="truncate">{project.project_name}</span>
      {project.unavailable_reason && (
        <span
          title={project.unavailable_reason}
          className="max-w-[55%] shrink-0 truncate text-[11px] text-muted-foreground"
        >
          {project.unavailable_reason}
        </span>
      )}
    </span>
  );
}

/**
 * 「全部」= 按 repo_key 去重后的逐日合计。调用方只传 ready 仓库；repos 契约上
 * 已按仓库去重，这里仍按 repo_key 归并一次，保证恒等式「共用仓库只算一次」
 * 不依赖载荷形态。
 */
function mergeByRepo(repos: CodeChangesRepo[]): DailyChange[] {
  const byDate = new Map<string, DailyChange>();
  for (const repo of repos) {
    for (const day of repo.daily) {
      const current = byDate.get(day.date) ?? {
        date: day.date,
        additions: 0,
        deletions: 0,
      };
      current.additions += day.additions;
      current.deletions += day.deletions;
      byDate.set(day.date, current);
    }
  }
  return Array.from(byDate.values()).sort((a, b) => a.date.localeCompare(b.date));
}

/* ─── 正负分列柱图 ───
   新增向上（绿）、删除向下（红），共享同一 px/行比例才能横向对比；
   零线位置按两侧最大值的比例分，两侧极值各画一条带数值的虚线网格。 */

const CHART_HEIGHT = 220;
const CHART_PADDING_X = 44;
const CHART_PADDING_TOP = 20;
/** 底部要容下「−最大值」标签与日期标签两层。 */
const CHART_PADDING_BOTTOM = 36;

/** 横轴标签：与 metric-chart 同一取法——从最后一个点按固定步长往前取，
 *  最后一个日期永远落在最后一个点正下方；此处刻意不复用组件内部函数，
 *  保持 metric-chart 零改动。 */
function xLabelIndexes(count: number, chartWidth: number): number[] {
  const last = count - 1;
  if (last < 1) return count === 1 ? [0] : [];
  const stride = Math.max(
    Math.ceil(last / 6),
    Math.ceil((48 * last) / Math.max(chartWidth, 1)),
    1,
  );
  const indexes: number[] = [];
  for (let index = last; index >= 0; index -= stride) indexes.push(index);
  return indexes.reverse();
}

function DivergingColumns({
  daily,
  emptyMessage,
}: {
  daily: DailyChange[];
  emptyMessage: string;
}) {
  const svgRef = useRef<SVGSVGElement>(null);
  const { boxRef, chartWidth } = useChartWidth();
  const [hovered, setHovered] = useState<{
    index: number;
    x: number;
    y: number;
    containerWidth: number;
  } | null>(null);

  const maxAdditions = Math.max(...daily.map((day) => day.additions), 0);
  const maxDeletions = Math.max(...daily.map((day) => day.deletions), 0);
  const isEmpty = daily.length === 0 || (maxAdditions === 0 && maxDeletions === 0);

  const plotHeight = CHART_HEIGHT - CHART_PADDING_TOP - CHART_PADDING_BOTTOM;
  const plotWidth = chartWidth - CHART_PADDING_X * 2;
  const scaleMax = maxAdditions + maxDeletions;
  const zeroY = CHART_PADDING_TOP + (maxAdditions / scaleMax) * plotHeight;
  const slotWidth = daily.length ? plotWidth / daily.length : plotWidth;
  const columnWidth = Math.min(slotWidth * 0.55, 12);
  const xOf = (index: number) => CHART_PADDING_X + slotWidth * (index + 0.5);
  const labelIndexes = useMemo(
    () => xLabelIndexes(daily.length, chartWidth),
    [daily.length, chartWidth],
  );

  const onMouseMove = (event: React.MouseEvent<SVGSVGElement>) => {
    if (!svgRef.current || daily.length === 0) return;
    const rect = svgRef.current.getBoundingClientRect();
    const svgX = ((event.clientX - rect.left) / rect.width) * chartWidth;
    let nearest = 0;
    let minDist = Infinity;
    for (let index = 0; index < daily.length; index++) {
      const dist = Math.abs(xOf(index) - svgX);
      if (dist < minDist) {
        minDist = dist;
        nearest = index;
      }
    }
    setHovered({
      index: nearest,
      x: event.clientX - rect.left,
      y: event.clientY - rect.top,
      containerWidth: rect.width,
    });
  };

  if (isEmpty) {
    // 空状态不画坐标轴，也不画零线：零线会让人误读成「有数据但都是 0」。
    // 高度收到 120px，右侧列两块的空态不再拉出一大片留白。
    return (
      <div ref={boxRef} className="w-full">
        <div className="flex h-[120px] items-center justify-center">
          <p className="text-xs text-muted-foreground">{emptyMessage}</p>
        </div>
      </div>
    );
  }

  const day = hovered ? daily[hovered.index] : null;

  return (
    <div className="relative">
      <div ref={boxRef} className="w-full">
        <svg
          ref={svgRef}
          viewBox={`0 0 ${chartWidth} ${CHART_HEIGHT}`}
          className="w-full overflow-visible"
          style={{ height: CHART_HEIGHT }}
          role="img"
          aria-label="diverging column chart"
          onMouseMove={onMouseMove}
          onMouseLeave={() => setHovered(null)}
        >
          {/* 两侧极值网格：给不出完整刻度阶梯的正负图一个可比的量级参照。
              某一侧全为 0 时不画该侧网格与标签（否则会出现「−0」）。 */}
          {maxAdditions > 0 && (
            <>
              <line
                x1={CHART_PADDING_X}
                y1={CHART_PADDING_TOP}
                x2={chartWidth - CHART_PADDING_X}
                y2={CHART_PADDING_TOP}
                className="stroke-border/50"
                strokeWidth="1"
                strokeDasharray="3 3"
              />
              <text
                x={6}
                y={CHART_PADDING_TOP - 6}
                textAnchor="start"
                className="fill-muted-foreground text-[11px] tabular-nums"
              >
                +{formatLines(maxAdditions)}
              </text>
            </>
          )}
          {maxDeletions > 0 && (
            <>
              <line
                x1={CHART_PADDING_X}
                y1={CHART_HEIGHT - CHART_PADDING_BOTTOM}
                x2={chartWidth - CHART_PADDING_X}
                y2={CHART_HEIGHT - CHART_PADDING_BOTTOM}
                className="stroke-border/50"
                strokeWidth="1"
                strokeDasharray="3 3"
              />
              <text
                x={6}
                y={CHART_HEIGHT - CHART_PADDING_BOTTOM + 12}
                textAnchor="start"
                className="fill-muted-foreground text-[11px] tabular-nums"
              >
                −{formatLines(maxDeletions)}
              </text>
            </>
          )}

          {/* 零线：新增/删除的分界，并标一个 0 刻度 */}
          <line
            x1={CHART_PADDING_X}
            y1={zeroY}
            x2={chartWidth - CHART_PADDING_X}
            y2={zeroY}
            className="stroke-border"
            strokeWidth="1"
          />
          <text
            x={6}
            y={zeroY + 4}
            textAnchor="start"
            className="fill-muted-foreground text-[11px] tabular-nums"
          >
            0
          </text>

          {/* 每日柱：新增向上绿、删除向下红；零值日不画（与现有 columns 变体一致） */}
          {daily.map((change, index) => {
            const dimmed = hovered !== null && hovered.index !== index;
            const addHeight =
              change.additions > 0
                ? Math.max(change.additions * (plotHeight / scaleMax), 2)
                : 0;
            const delHeight =
              change.deletions > 0
                ? Math.max(change.deletions * (plotHeight / scaleMax), 2)
                : 0;
            return (
              <g key={change.date}>
                {addHeight > 0 && (
                  <rect
                    data-dir="add"
                    data-date={change.date}
                    data-value={change.additions}
                    x={xOf(index) - columnWidth / 2}
                    y={Math.max(zeroY - addHeight, CHART_PADDING_TOP)}
                    width={columnWidth}
                    height={Math.min(
                      addHeight,
                      zeroY - CHART_PADDING_TOP,
                    )}
                    className="fill-emerald-500/80"
                    opacity={dimmed ? 0.4 : 1}
                  />
                )}
                {delHeight > 0 && (
                  <rect
                    data-dir="del"
                    data-date={change.date}
                    data-value={change.deletions}
                    x={xOf(index) - columnWidth / 2}
                    y={zeroY}
                    width={columnWidth}
                    height={Math.min(
                      delHeight,
                      CHART_HEIGHT - CHART_PADDING_BOTTOM - zeroY,
                    )}
                    className="fill-red-500/70"
                    opacity={dimmed ? 0.4 : 1}
                  />
                )}
              </g>
            );
          })}

          {/* 悬浮指示线 */}
          {hovered && (
            <line
              x1={xOf(hovered.index)}
              y1={CHART_PADDING_TOP}
              x2={xOf(hovered.index)}
              y2={CHART_HEIGHT - CHART_PADDING_BOTTOM}
              stroke="currentColor"
              strokeWidth="1"
              strokeDasharray="4 4"
              className="text-muted-foreground/40"
            />
          )}

          {/* 日期标签画在图内底部，与数据点共用同一套 x 坐标 */}
          {labelIndexes.map((index) => (
            <text
              key={daily[index].date}
              x={xOf(index)}
              y={CHART_HEIGHT - 8}
              textAnchor="middle"
              className="fill-muted-foreground text-[11px]"
            >
              {daily[index].date.slice(5)}
            </text>
          ))}
        </svg>
      </div>

      {hovered && day && (
        <div
          className="pointer-events-none absolute z-50 min-w-[140px] rounded-lg border bg-popover px-3 py-2 shadow-lg"
          style={{
            left: Math.min(hovered.x + 16, hovered.containerWidth - 150),
            top: Math.max(hovered.y - 10, 0),
          }}
        >
          <div className="mb-1.5 text-xs font-medium text-popover-foreground">
            {day.date}
          </div>
          <div className="space-y-1 text-[11px] tabular-nums">
            <div className="text-emerald-700 dark:text-emerald-400">
              新增 +{formatLines(day.additions)}
            </div>
            <div className="text-red-600 dark:text-red-400">
              删除 −{formatLines(day.deletions)}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
