import { useImperativeHandle, useState, type Ref } from "react";
import { Link } from "react-router";
import {
  ArrowLeft,
  CheckCircle2,
  Clock,
  ExternalLink,
  ListChecks,
  Play,
  Sparkles,
  Trash2,
  Undo2,
} from "lucide-react";
import { GitHubContent } from "@/components/github-content";
import { CollaborationArea } from "@/components/issues/collaboration-area";
import { CopyIssuePromptButton } from "@/components/issues/copy-issue-prompt-button";
import { LaunchIssueThreadDialog } from "@/components/issues/launch-issue-thread-dialog";
import { IssueWorkflowStatusBadge } from "@/components/issues/issue-workflow-status-badge";
import { Button, buttonVariants } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useIssue } from "@/lib/hooks/use-issues";
import { useIssueCollab } from "@/lib/hooks/use-issue-collab";
import { useEnvironments } from "@/lib/hooks/use-threads";
import {
  buildBoardSourceSearchParams,
  type BoardIssueColumnContext,
} from "@/lib/issue-list-context";
import { ISSUE_WORKFLOW_STATUS_LABELS } from "@/lib/issue-workflow-status";
import { canOperate } from "@/lib/threads-compose";
import { cn } from "@/lib/utils";
import { formatRelativeTime } from "@/lib/utils/format";

function StatePill({ state }: { state: Issue["state"] }) {
  const open = state === "open";
  return (
    <span
      className={cn(
        "inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-medium",
        open
          ? "border-emerald-500/20 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
          : "border-rose-500/20 bg-rose-500/10 text-rose-600 dark:text-rose-400",
      )}
    >
      {open ? "Open" : "Closed"}
    </span>
  );
}

function DependencyChip({
  dep,
  onPeek,
}: {
  dep: RecommendationDependency;
  onPeek: () => void;
}) {
  const closed = dep.state === "closed";
  const done = closed || dep.workflow_status === "done";
  const label = closed
    ? "已关闭"
    : ISSUE_WORKFLOW_STATUS_LABELS[dep.workflow_status];

  const statusClass = done
    ? "text-muted-foreground"
    : dep.workflow_status === "in_progress"
      ? "text-amber-600 dark:text-amber-400"
      : "text-slate-600 dark:text-slate-400";

  return (
    <button
      type="button"
      onClick={onPeek}
      title={`查看 ${dep.reference}`}
      className="inline-flex max-w-full items-center gap-1.5 rounded-md border bg-muted/40 px-1.5 py-0.5 text-xs hover:bg-muted"
    >
      <span className="shrink-0 font-mono text-[11px] text-muted-foreground">
        {dep.reference}
      </span>
      <span
        className={cn(
          "min-w-0 truncate",
          done && "text-muted-foreground line-through",
        )}
      >
        {dep.title}
      </span>
      <span className={cn("shrink-0", statusClass)}>{label}</span>
    </button>
  );
}

/** 只读任务清单：勾选态仅展示，不挂编辑交互。 */
function ReadOnlyChecklist({ issue }: { issue: Issue }) {
  const checklist = issue.internal_meta?.checklist ?? [];
  if (checklist.length === 0) return null;
  const done = checklist.filter((item) => item.is_completed).length;
  const percent = Math.round((done * 100) / checklist.length);
  return (
    <section aria-label="任务清单" className="space-y-2">
      <div className="flex items-center justify-between">
        <h3 className="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
          <ListChecks className="h-3.5 w-3.5" />
          任务清单
        </h3>
        <span className="text-xs text-muted-foreground tabular-nums">
          {done}/{checklist.length} 项完成
        </span>
      </div>
      <div className="h-1.5 overflow-hidden rounded-full bg-muted">
        <div
          className={cn(
            "h-full rounded-full",
            percent >= 100 ? "bg-emerald-500" : "bg-amber-500",
          )}
          style={{ width: `${percent}%` }}
        />
      </div>
      <ul className="space-y-1.5">
        {checklist.map((item) => (
          <li key={item.id} className="flex items-center gap-2 text-sm">
            <span
              className={cn(
                "inline-flex h-4 w-4 shrink-0 items-center justify-center rounded border",
                item.is_completed
                  ? "border-emerald-500 bg-emerald-500 text-white"
                  : "border-input bg-background text-transparent",
              )}
            >
              <CheckCircle2 className="h-3 w-3" />
            </span>
            <span
              className={cn(
                "min-w-0",
                item.is_completed && "text-muted-foreground line-through",
              )}
            >
              {item.title}
            </span>
          </li>
        ))}
      </ul>
    </section>
  );
}

function IssueLabels({ issue }: { issue: Issue }) {
  const labels =
    issue.source === "github"
      ? (issue.github?.labels ?? [])
      : (issue.internal_meta?.labels ?? []);
  if (labels.length === 0) return null;
  return (
    <div className="flex flex-wrap gap-1.5">
      {labels.map((label) => (
        <span
          key={label.name}
          className="inline-flex items-center rounded-full border px-2 py-0.5 text-xs font-medium"
          style={{
            backgroundColor: `#${label.color}15`,
            borderColor: `#${label.color}30`,
            color: `#${label.color}`,
          }}
        >
          {label.name}
        </span>
      ))}
    </div>
  );
}

/** 父组件键盘入口：Enter 打开启动弹框（无其他副作用）。 */
export interface RecommendationDetailPaneHandle {
  openLaunchDialog: () => void;
}

interface RecommendationDetailPaneProps {
  /** 当前选中的推荐条目。 */
  item: IssueRecommendation;
  /** 推荐中条目：打开延后对话框。 */
  onDefer: () => void;
  /** 已延后条目：移回推荐。 */
  onRestore: () => void;
  /** 已延后条目：彻底移除（不可逆，由父组件弹确认框）。 */
  onRemove: () => void;
  /** 移回推荐请求进行中。 */
  restorePending?: boolean;
  /** Enter 键启动入口：打开当前展示条目的启动弹框。 */
  launchHandleRef: Ref<RecommendationDetailPaneHandle>;
  /** 跨项目（全量推荐）时在标题行补项目名。 */
  showProject?: boolean;
  /** 按 issue 所在列编码详情页来源上下文；列未知（含 issue 未加载）时不带参数。 */
  getIssueColumnContext?: (issue: Issue) => BoardIssueColumnContext | null;
}

/**
 * 推荐弹框右栏：选中条目的只读详情（无评论/时间线）。
 * 前置依赖 chip 点击切到该依赖的「看一眼」视图（可为推荐列表外的 issue），
 * 顶部「← 返回 <reference>」回链回到选中条目；peek 下隐藏推荐理由与操作入口。
 * 切换选中项时由父组件以 key 重挂载本组件，peek 状态随之重置。
 */
export function RecommendationDetailPane({
  item,
  onDefer,
  onRestore,
  onRemove,
  restorePending = false,
  launchHandleRef,
  showProject = false,
  getIssueColumnContext,
}: RecommendationDetailPaneProps) {
  const [peekDep, setPeekDep] = useState<RecommendationDependency | null>(null);
  const [launchOpen, setLaunchOpen] = useState(false);
  const peeking = peekDep !== null;
  const displayIssueId = peekDep?.issue_id ?? item.issue.id;

  const { data: issue, isLoading, isError, refetch } = useIssue(displayIssueId);
  const { data: collab } = useIssueCollab(displayIssueId);
  const hasCollab = !!(collab?.consensus || collab?.summary);

  // 「启动线程…」只在存在可操作环境时出现；环境绑定与否交给弹框处理
  const { data: launchEnvironments } = useEnvironments();
  const hasOperableEnvironment = (launchEnvironments ?? []).some((env) =>
    canOperate(env),
  );

  useImperativeHandle(
    launchHandleRef,
    (): RecommendationDetailPaneHandle => ({
      openLaunchDialog: () => setLaunchOpen(true),
    }),
    [],
  );

  return (
    <div className="flex min-h-0 min-w-0 flex-col">
      {peeking && (
        <div className="border-b px-5 py-2">
          <button
            type="button"
            onClick={() => setPeekDep(null)}
            className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground"
          >
            <ArrowLeft className="h-3 w-3" />
            返回 {item.issue.reference}
          </button>
        </div>
      )}

      <div className="min-h-0 flex-1 space-y-4 overflow-y-auto px-5 py-4">
        {isLoading ? (
          <div className="space-y-3">
            <Skeleton className="h-6 w-2/3" />
            <Skeleton className="h-24" />
            <Skeleton className="h-24" />
          </div>
        ) : isError || !issue ? (
          <div className="flex min-h-40 flex-col items-center justify-center gap-3 py-8">
            <p className="text-sm text-muted-foreground" role="status">
              详情加载失败
            </p>
            <Button
              variant="outline"
              size="sm"
              onClick={() => void refetch()}
            >
              重试
            </Button>
          </div>
        ) : (
          <>
            <div>
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono text-xs text-muted-foreground">
                  {issue.reference}
                </span>
                <StatePill state={issue.state} />
                <IssueWorkflowStatusBadge
                  size="xs"
                  status={issue.internal_meta?.workflow_status}
                />
              </div>
              <h2 className="mt-1.5 text-base font-semibold leading-snug">
                {issue.title}
              </h2>
              {showProject && !peeking && item.issue.project_name ? (
                <p className="mt-0.5 text-xs text-muted-foreground">
                  {item.issue.project_name}
                </p>
              ) : null}
            </div>

            {!peeking && item.status === "deferred" && (
              <div className="rounded-lg border bg-muted/40 px-3 py-2.5">
                <p className="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
                  <Clock className="h-3 w-3" />
                  已延后
                  {item.deferred_at
                    ? ` · ${formatRelativeTime(item.deferred_at)}`
                    : ""}
                </p>
                {item.defer_note ? (
                  <p className="mt-1 text-sm leading-relaxed whitespace-pre-wrap text-foreground/90">
                    {item.defer_note}
                  </p>
                ) : null}
              </div>
            )}

            {!peeking && (
              <div className="rounded-lg border border-violet-500/20 bg-violet-500/5 px-3 py-2.5">
                <p className="flex items-center gap-1.5 text-xs font-medium text-violet-600 dark:text-violet-400">
                  <Sparkles className="h-3 w-3" />
                  推荐理由
                </p>
                <p className="mt-1 text-sm leading-relaxed whitespace-pre-wrap text-foreground/90">
                  {item.reason}
                </p>
              </div>
            )}

            {!peeking && item.dependencies.length > 0 && (
              <div className="flex items-start gap-2">
                <span className="shrink-0 py-0.5 text-xs text-muted-foreground">
                  前置
                </span>
                <div className="flex min-w-0 flex-wrap gap-1.5">
                  {item.dependencies.map((dep) => (
                    <DependencyChip
                      key={dep.issue_id}
                      dep={dep}
                      onPeek={() => setPeekDep(dep)}
                    />
                  ))}
                </div>
              </div>
            )}

            {issue.body || issue.body_html ? (
              <div className="markdown-body text-sm">
                <GitHubContent html={issue.body_html} markdown={issue.body} />
              </div>
            ) : (
              <p className="text-sm italic text-muted-foreground">暂无描述</p>
            )}

            <ReadOnlyChecklist issue={issue} />
            <IssueLabels issue={issue} />
            {hasCollab && (
              <CollaborationArea issueId={issue.id} readOnly />
            )}
          </>
        )}
      </div>

      <div className="flex items-center gap-1 border-t px-5 py-2.5">
        {/* 详情拉取失败/加载中也保留逃生口：推荐条目与依赖摘要自带 id 与 project_id */}
        {hasOperableEnvironment && (
          <Button
            variant="outline"
            size="sm"
            className="h-7 gap-1.5 text-xs"
            onClick={() => setLaunchOpen(true)}
          >
            <Play className="h-3.5 w-3.5" />
            启动线程…
          </Button>
        )}
        <CopyIssuePromptButton
          projectId={issue?.project_id ?? peekDep?.project_id ?? item.issue.project_id}
          issueId={issue?.id ?? displayIssueId}
          issueReference={
            issue?.reference ?? peekDep?.reference ?? item.issue.reference
          }
          reason={peeking ? undefined : item.reason}
        />
        {!peeking &&
          (item.status === "deferred" ? (
            <>
              <Button
                variant="outline"
                size="sm"
                className="h-7 gap-1.5 text-xs"
                onClick={onRestore}
                disabled={restorePending}
              >
                <Undo2 className="h-3.5 w-3.5" />
                {restorePending ? "移回中..." : "移回推荐"}
              </Button>
              <Button
                variant="ghost"
                size="sm"
                className="h-7 gap-1.5 text-xs text-muted-foreground hover:text-destructive"
                onClick={onRemove}
              >
                <Trash2 className="h-3.5 w-3.5" />
                彻底移除
              </Button>
            </>
          ) : (
            <Button
              variant="ghost"
              size="sm"
              className="h-7 gap-1.5 text-xs text-muted-foreground hover:text-foreground"
              onClick={onDefer}
            >
              <Clock className="h-3.5 w-3.5" />
              延后处理
            </Button>
          ))}
        <Link
          to={{
            pathname: `/projects/${issue?.project_id ?? peekDep?.project_id ?? item.issue.project_id}/issues/${issue?.id ?? displayIssueId}`,
            search: issue
              ? (() => {
                  // 取实际展示问题（含 peek 依赖）的列上下文；列未知时不带来源参数
                  const columnContext =
                    getIssueColumnContext?.(issue) ?? null;
                  const search = columnContext
                    ? buildBoardSourceSearchParams(columnContext).toString()
                    : "";
                  return search ? `?${search}` : "";
                })()
              : "",
          }}
          className={cn(
            buttonVariants({ variant: "ghost", size: "sm" }),
            "ml-auto h-7 gap-1.5 text-xs text-muted-foreground hover:text-foreground",
          )}
        >
          <ExternalLink className="h-3.5 w-3.5" />
          打开完整详情页
        </Link>
      </div>

      <LaunchIssueThreadDialog
        open={launchOpen}
        onOpenChange={setLaunchOpen}
        projectId={
          issue?.project_id ?? peekDep?.project_id ?? item.issue.project_id
        }
        issue={
          issue
            ? { id: issue.id, reference: issue.reference, title: issue.title }
            : peekDep
              ? {
                  id: peekDep.issue_id,
                  reference: peekDep.reference,
                  title: peekDep.title,
                }
              : item.issue
        }
        reason={peeking ? undefined : item.reason}
      />
    </div>
  );
}
