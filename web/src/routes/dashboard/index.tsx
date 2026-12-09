import { useMemo } from "react";
import {
  Activity,
  Bug,
  CalendarDays,
  FolderKanban,
  Plus,
  TriangleAlert,
} from "lucide-react";
import { Link } from "react-router";
import { Header } from "@/components/layout/header";
import {
  MetricChart,
  type MetricChartPoint,
  type MetricChartSeriesPoint,
} from "@/components/dashboard/metric-chart";
import { FlowCard } from "@/components/dashboard/flow-card";
import { CodeScaleCard } from "@/components/dashboard/code-scale-card";
import { CodeChangesCard } from "@/components/dashboard/code-changes-card";
import { Card, CardContent } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useDashboardOverview } from "@/lib/hooks/use-dashboard";
import { useProjects } from "@/lib/hooks/use-projects";
import { cn } from "@/lib/utils";

function formatDateLabel(date: string) {
  return date.slice(5);
}

/** 日均数量小于 0.1 时保留「有数据」的语义，不要四舍五入成 0.0。 */
function formatDailyAverage(value: number) {
  if (value > 0 && value < 0.1) return "<0.1";
  return value.toFixed(1);
}

function formatDate() {
  const now = new Date();
  const options: Intl.DateTimeFormatOptions = {
    year: "numeric",
    month: "long",
    day: "numeric",
    weekday: "long",
  };
  return now.toLocaleDateString("zh-CN", options);
}

function getGreeting() {
  const hour = new Date().getHours();
  if (hour < 6) return "夜深了";
  if (hour < 12) return "早上好";
  if (hour < 14) return "中午好";
  if (hour < 18) return "下午好";
  return "晚上好";
}

const BAR_CHART_MAX_ROWS = 10;

export default function DashboardPage() {
  const { data, isLoading, isError, refetch } = useDashboardOverview();
  const { data: projectsData } = useProjects();
  // 仪表盘统计口径不含搁置项目（后端排除）；这里只提示它们存在，可去项目页查看
  const shelvedCount =
    projectsData?.items.filter((p) => p.is_shelved).length ?? 0;
  // 失败但已有缓存时（refetch 失败，isLoading=false、data 仍是旧值）也不能把旧数字
  // 当成当前状态：所有数字与趋势展示统一走这一个条件。
  const unavailable = isLoading || isError;

  // 右列两张卡的项目顺序要一致（按位置对照才不会错位）。「代码变更」的载荷
  // 不带行数，所以由这里用「代码规模」的仓库行数排一遍：行数降序、未采集成功
  // 沉底、再按项目名。
  const codeProjectOrder = useMemo<string[] | undefined>(() => {
    const changes = data?.code_changes;
    if (!changes) return undefined;
    const byKey = new Map(
      (data?.code_scale?.repos ?? []).map((repo) => [repo.repo_key, repo]),
    );
    const rank = (project: { repo_key?: string }) => {
      const repo = project.repo_key ? byKey.get(project.repo_key) : undefined;
      return repo && repo.status === "ready" ? repo.code_lines : -1;
    };
    return changes.projects
      .slice()
      .sort(
        (a, b) =>
          rank(b) - rank(a) || a.project_name.localeCompare(b.project_name, "zh"),
      )
      .map((project) => project.project_id);
  }, [data?.code_changes, data?.code_scale]);

  const openIssuePoints = useMemo<MetricChartPoint[]>(() => {
    return (
      data?.open_issues_by_project.map((item) => ({
        id: item.project_id,
        label: item.project_name,
        shortLabel: item.project_name,
        value: item.open_issue_count,
        href: `/projects/${item.project_id}/issues?state=open`,
      })) ?? []
    );
  }, [data]);

  const dailyResolvedPoints = useMemo<MetricChartSeriesPoint[]>(() => {
    // 面积图只画总量：后端不再回传逐项目拆分，单系列值即当日已解决总数。
    return (
      data?.daily_resolved.map((item) => ({
        label: item.date,
        shortLabel: formatDateLabel(item.date),
        value: item.resolved_count,
        series: item.resolved_count
          ? [{ id: "total", name: "已解决", value: item.resolved_count }]
          : [],
      })) ?? []
    );
  }, [data]);

  // 流转效率：新建 vs 已解决按 date 对齐成两条堆叠序列（纯展示，不做方向判断）。
  const flowPoints = useMemo<MetricChartSeriesPoint[]>(() => {
    if (!data?.flow) return [];
    const resolvedByDate = new Map(
      data.daily_resolved.map((point) => [point.date, point.resolved_count]),
    );
    return data.flow.daily_created.map((point) => {
      const resolved = resolvedByDate.get(point.date) ?? 0;
      return {
        label: point.date,
        shortLabel: formatDateLabel(point.date),
        value: point.created_count + resolved,
        series: [
          { id: "created", name: "新建", value: point.created_count },
          { id: "resolved", name: "已解决", value: resolved },
        ],
      };
    });
  }, [data]);

  const configuredProjectCount = data?.open_issues_by_project.length ?? 0;
  const projectsWithOpenIssues =
    data?.open_issues_by_project.filter((item) => item.open_issue_count > 0)
      .length ?? 0;
  const totalOpenIssues =
    data?.open_issues_by_project.reduce(
      (sum, item) => sum + item.open_issue_count,
      0,
    ) ?? 0;
  const totalResolvedIssues =
    data?.daily_resolved.reduce(
      (sum, item) => sum + item.resolved_count,
      0,
    ) ?? 0;

  const avgDailyResolved = useMemo(() => {
    if (!data?.daily_resolved.length) return 0;
    return totalResolvedIssues / data.daily_resolved.length;
  }, [data, totalResolvedIssues]);

  return (
    <div className="flex min-h-full flex-col bg-background">
      <Header title="仪表盘" />

      <div className="flex-1 space-y-8 p-4 md:p-6">
        {/* Hero：问候语不依赖数据可用性（「今天」是 UTC 日，不能用于东八区早上），
            加载/失败也照常显示，绝不拼进旧数字。 */}
        <section className="space-y-1">
          <p className="text-xs font-medium tracking-wide text-muted-foreground uppercase">
            {formatDate()}
          </p>
          <h2 className="text-2xl font-bold tracking-tight md:text-3xl">
            {getGreeting()}，查看项目概况
          </h2>
        </section>

        {/* 概览请求失败时不要把「没有数据」当成「没有项目」 */}
        {isError && (
          <div
            role="alert"
            className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-destructive/40 bg-destructive/[0.06] px-4 py-3"
          >
            <div className="flex items-center gap-2 text-sm text-destructive">
              <TriangleAlert className="h-4 w-4 shrink-0" />
              仪表盘数据加载失败，下面的统计不代表当前状态。
            </div>
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                void refetch();
              }}
            >
              重试
            </Button>
          </div>
        )}

        <div className="grid items-start gap-8 xl:grid-cols-2">
          {/* 左列：KPI → 流转效率 → 图表；窄屏按 DOM 顺序单列 */}
          <div className="space-y-8">
            {/* KPI Cards */}
            <section className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
              <KpiCard
                icon={FolderKanban}
                label="已配置项目"
                value={unavailable ? null : configuredProjectCount}
                isLoading={isLoading}
                tone="neutral"
                href="/projects"
              />
              <KpiCard
                icon={Bug}
                label="剩余开启问题"
                value={unavailable ? null : totalOpenIssues}
                isLoading={isLoading}
                tone={
                  unavailable
                    ? "neutral"
                    : totalOpenIssues > 0
                      ? "warning"
                      : "neutral"
                }
              />
              <KpiCard
                icon={CalendarDays}
                label="近 30 天已解决"
                value={unavailable ? null : totalResolvedIssues}
                isLoading={isLoading}
                tone={
                  unavailable
                    ? "neutral"
                    : totalResolvedIssues > 0
                      ? "positive"
                      : "neutral"
                }
                // 迷你趋势只给这一张卡：最后一点是尚未结束的 UTC 当天，
                // 仅展示不判断方向。
                sparkline={
                  unavailable
                    ? undefined
                    : data?.daily_resolved
                        .slice(-7)
                        .map((point) => point.resolved_count)
                }
              />
            </section>

            {shelvedCount > 0 && (
              <p className="-mt-4 text-xs text-muted-foreground">
                另有 {shelvedCount} 个项目已搁置
              </p>
            )}

            {/* 流转效率：属趋势段，放在 KPI 之后、图表之前，
                让 1440×900 首屏至少入镜卡头；仅 DOM 顺序，不改样式 */}
            {!isLoading && !isError && data?.flow && (
              <FlowCard flow={data.flow} points={flowPoints} />
            )}

            {/* Charts：左列内纵向堆叠（半宽列里并排会挤坏刻度） */}
            <section className="space-y-6">
              <Card className="overflow-hidden">
                <CardContent className="p-5">
                  <div className="mb-5 flex items-center justify-between">
                    <div>
                      <h3 className="text-sm font-semibold">开放问题</h3>
                      <p className="text-xs text-muted-foreground">
                        {unavailable
                          ? "—"
                          : `${projectsWithOpenIssues} 个项目有开启问题`}
                      </p>
                    </div>
                    {!unavailable && totalOpenIssues > 0 && (
                      <span className="rounded-full bg-primary/10 px-2.5 py-0.5 text-xs font-medium text-primary">
                        总计 {totalOpenIssues}
                      </span>
                    )}
                  </div>
                  {isLoading ? (
                    <ChartSkeleton />
                  ) : isError ? (
                    <ChartFailure />
                  ) : (
                    <MetricChart
                      points={openIssuePoints}
                      variant="bar"
                      emptyMessage="暂无已配置项目"
                      maxRows={BAR_CHART_MAX_ROWS}
                      collapsedLabel={(hidden) =>
                        `其他 ${hidden.length} 个项目共 ${hidden.reduce(
                          (sum, p) => sum + p.value,
                          0,
                        )} 条`
                      }
                      emptyAction={
                        <Button
                          size="sm"
                          variant="outline"
                          render={<Link to="/projects" />}
                        >
                          <Plus />
                          去创建项目
                        </Button>
                      }
                    />
                  )}
                </CardContent>
              </Card>

              <Card className="overflow-hidden">
                <CardContent className="p-5">
                  <div className="mb-5 flex items-center justify-between">
                    <div>
                      <h3 className="text-sm font-semibold">每日已解决</h3>
                      <p className="text-xs text-muted-foreground">
                        近 30 天 · UTC 日
                      </p>
                    </div>
                    {!unavailable && totalResolvedIssues > 0 && (
                      <span className="text-xs font-medium text-muted-foreground">
                        日均 {formatDailyAverage(avgDailyResolved)}
                      </span>
                    )}
                  </div>
                  {isLoading ? (
                    <ChartSkeleton />
                  ) : isError ? (
                    <ChartFailure />
                  ) : (
                    <MetricChart
                      points={dailyResolvedPoints}
                      variant="area"
                      colorIndex={1}
                      lastPointLabel="今日"
                      emptyMessage="暂无已解决问题数据"
                    />
                  )}
                </CardContent>
              </Card>
            </section>
          </div>

          {/* 右列（INT-250）：代码规模 → 代码变更；
              与其余卡片同款 unavailable 门禁，加载/失败不渲染旧值 */}
          <div className="space-y-6">
            {!isLoading && !isError && data?.code_scale && (
              <CodeScaleCard scale={data.code_scale} />
            )}
            {!isLoading && !isError && data?.code_changes && (
              <CodeChangesCard
                changes={data.code_changes}
                projectOrder={codeProjectOrder}
              />
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

/* ─── 通用 ─── */

function KpiCard({
  icon: Icon,
  label,
  value,
  isLoading,
  tone = "neutral",
  href,
  sparkline,
}: {
  icon: typeof Activity;
  label: string;
  value: number | null;
  isLoading: boolean;
  tone?: "neutral" | "warning" | "positive";
  href?: string;
  /** 7 天迷你趋势（仅近 30 天已解决卡）；全零不画，避免噪音。 */
  sparkline?: number[];
}) {
  const toneClasses = {
    neutral: "bg-muted/40 ring-foreground/10 hover:ring-foreground/20",
    warning:
      "bg-amber-500/[0.06] ring-amber-500/20 hover:ring-amber-500/30 dark:bg-amber-500/10",
    positive:
      "bg-emerald-500/[0.06] ring-emerald-500/20 hover:ring-emerald-500/30 dark:bg-emerald-500/10",
  };

  // tone 色只上数值与图标（视觉 round1 V4）：原来卡根节点的 amber/emerald-700
  // 会让标签（继承 + opacity-70）在浅色底上对比度只剩 ~2.7–3.0:1；标签行
  // 固定中性色，不随 tone 变。
  const toneText = {
    neutral: "text-foreground",
    warning: "text-amber-700 dark:text-amber-400",
    positive: "text-emerald-700 dark:text-emerald-400",
  };

  const className = cn(
    "flex flex-col gap-3 rounded-2xl p-5 ring-1 transition-all duration-300",
    toneClasses[tone],
    href && "cursor-pointer",
  );

  const body = (
    <>
      <div className="flex items-center gap-2 text-xs font-medium text-gray-700 dark:text-gray-300">
        <Icon className={cn("h-4 w-4", toneText[tone])} />
        <span>{label}</span>
      </div>
      {isLoading ? (
        <Skeleton className="h-10 w-24" />
      ) : (
        <div
          data-testid="kpi-value"
          className={cn(
            "tracking-tighter tabular-nums",
            value === null
              ? "text-3xl font-normal text-muted-foreground"
              : cn("text-4xl font-bold", toneText[tone]),
          )}
        >
          {value ?? "—"}
        </div>
      )}
      {!isLoading && sparkline && (
        <Sparkline values={sparkline} tone={tone} />
      )}
    </>
  );

  return href ? (
    <Link to={href} className={className}>
      {body}
    </Link>
  ) : (
    <div className={className}>{body}</div>
  );
}

/** 7 天 sparkline：最后一格是尚未结束的 UTC 当天，仅展示不判断方向。 */
function Sparkline({
  values,
  tone,
}: {
  values: number[];
  tone: "neutral" | "warning" | "positive";
}) {
  if (values.length < 2 || values.every((value) => value === 0)) return null;
  const max = Math.max(...values);
  // viewBox 用比例单位（宽 100）+ preserveAspectRatio="none"，横向撑满卡片
  // 内容宽度（视觉 round1 V3）；描边配 non-scaling-stroke，避免非等比拉伸
  // 后线条粗细不均；圆点会被拉伸压变形，所以不画点。
  const width = 100;
  const height = 24;
  const linePoints = values
    .map((value, index) => {
      const x = (index / (values.length - 1)) * width;
      const y = height - 2 - (value / max) * (height - 4);
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    })
    .join(" ");
  const areaPoints = `0,${height} ${linePoints} ${width},${height}`;
  const stroke = {
    neutral: "text-muted-foreground",
    warning: "text-amber-700 dark:text-amber-400",
    positive: "text-emerald-700 dark:text-emerald-400",
  }[tone];

  return (
    <div className="space-y-1">
      <svg
        viewBox={`0 0 ${width} ${height}`}
        className={cn("h-6 w-full", stroke)}
        preserveAspectRatio="none"
        aria-hidden="true"
        data-testid="kpi-sparkline"
      >
        {/* 线下同色淡面积（视觉 round1 V3）：趋势带表达方向感 */}
        <polygon points={areaPoints} fill="currentColor" opacity={0.12} />
        <polyline
          points={linePoints}
          fill="none"
          stroke="currentColor"
          strokeWidth="1.5"
          strokeLinejoin="round"
          strokeLinecap="round"
          vectorEffect="non-scaling-stroke"
        />
      </svg>
      {/* 窗口说明（round4 X5）：sparkline 只画尾 7 天，与卡标题「近 30 天」
          不同窗，不标会被读成同一个口径。 */}
      <p className="text-[11px] text-muted-foreground">近 7 天</p>
    </div>
  );
}

function ChartSkeleton() {
  return (
    <div className="space-y-4">
      <Skeleton className="h-4 w-40" />
      <Skeleton className="h-[200px] w-full" />
      <Skeleton className="h-8 w-full" />
    </div>
  );
}

function ChartFailure() {
  return (
    <div className="flex h-[240px] items-center justify-center px-4 text-center text-xs text-muted-foreground">
      数据加载失败，请在上方重试。
    </div>
  );
}
