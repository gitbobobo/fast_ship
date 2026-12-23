import { useState } from "react";
import { Link, useSearchParams } from "react-router";
import {
  ChevronLeft,
  ChevronRight,
  Copy,
  Inbox,
  Trash2,
} from "lucide-react";
import { Header } from "@/components/layout/header";
import { HeaderActions } from "@/components/layout/header-actions";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Card, CardContent } from "@/components/ui/card";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog";
import { Skeleton } from "@/components/ui/skeleton";
import {
  useClearProjectLogs,
  useDeleteLogRun,
  useLogRuns,
} from "@/lib/hooks/use-logs";
import {
  urlSearchValue,
  useUrlSearchField,
} from "@/lib/hooks/use-url-search-field";
import { ResetFiltersButton } from "@/components/filters/reset-filters-button";
import {
  ProjectBreadcrumb,
  ProjectPageGate,
} from "@/components/projects/project-page-chrome";
import { copyWithToast } from "@/lib/copy";
import { toast } from "sonner";

function datetimeLocalToISO(value: string): string | undefined {
  if (!value) return undefined;
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return undefined;
  return date.toISOString();
}

function formatTime(value: string | null): string {
  if (!value) return "—";
  return new Date(value).toLocaleString();
}

export default function LogsPage() {
  // 项目上下文只认路径：列表加载中先渲染占位（冷启动无效 ID 不给数据请求窗口），
  // 确认无效整页空态，其余放行（列表查询失败交给页面自身兜底）
  return (
    <ProjectPageGate>
      {({ projectId, project }) => (
        <LogsPageContent projectId={projectId} project={project} />
      )}
    </ProjectPageGate>
  );
}

function LogsPageContent({
  projectId,
  project,
}: {
  projectId: string;
  project: Project | undefined;
}) {
  const [searchParams, setSearchParams] = useSearchParams();

  const runIdFilter = searchParams.get("run_id") ?? "";
  const sourceFilter = searchParams.get("source") ?? "";
  const fromFilter = searchParams.get("from_local") ?? "";
  const toFilter = searchParams.get("to_local") ?? "";
  const page = Math.max(Number(searchParams.get("page") ?? "1") || 1, 1);

  const {
    data: runsData,
    isLoading: runsLoading,
    isError: runsError,
  } = useLogRuns(projectId, {
    run_id: runIdFilter || undefined,
    source: sourceFilter || undefined,
    from: datetimeLocalToISO(fromFilter),
    to: datetimeLocalToISO(toFilter),
    page,
    page_size: 50,
  });

  const [pendingDeleteRunId, setPendingDeleteRunId] = useState<string | null>(
    null,
  );

  const deleteRun = useDeleteLogRun(projectId);
  const clearProjectLogs = useClearProjectLogs(projectId);

  const runs = runsData?.items ?? [];
  const total = runsData?.total ?? 0;
  const pageSize = runsData?.page_size ?? 50;
  const totalPages = Math.max(Math.ceil(total / pageSize), 1);

  const updateSearchParams = (
    updates: Record<string, string | null>,
    resetPage = false,
  ) => {
    const next = new URLSearchParams(searchParams);
    for (const [key, value] of Object.entries(updates)) {
      if (!value) {
        next.delete(key);
      } else {
        next.set(key, value);
      }
    }
    if (resetPage) {
      next.delete("page");
    }
    setSearchParams(next, { replace: true });
  };

  const runIdField = useUrlSearchField(
    runIdFilter,
    (next) => updateSearchParams({ run_id: next || null }, true),
    urlSearchValue("run_id"),
  );
  const sourceField = useUrlSearchField(
    sourceFilter,
    (next) => updateSearchParams({ source: next || null }, true),
    urlSearchValue("source"),
  );

  const handleResetFilters = () => {
    // 项目已在路径里，重置筛选只清页面内 query，不再回写 project
    setSearchParams(new URLSearchParams(), { replace: true });
  };

  const canResetFilters =
    runIdFilter.length > 0 ||
    sourceFilter.length > 0 ||
    fromFilter.length > 0 ||
    toFilter.length > 0 ||
    page > 1;

  const handleDeleteRun = async (runId: string) => {
    try {
      await deleteRun.mutateAsync(runId);
      toast.success("已删除该运行日志");
      setPendingDeleteRunId(null);
    } catch {
      toast.error("删除失败，请稍后重试");
    }
  };

  const handleClearProject = async () => {
    try {
      await clearProjectLogs.mutateAsync();
      toast.success("已清空项目日志");
    } catch {
      toast.error("清空失败，请稍后重试");
    }
  };

  return (
    <>
      <Header
        title={<ProjectBreadcrumb section="日志" project={project} />}
        actions={
          <HeaderActions
            primary={
              <AlertDialog>
                <AlertDialogTrigger
                  render={
                    <Button variant="outline" size="sm" className="text-destructive">
                      <Trash2 className="h-4 w-4" />
                      清空项目日志
                    </Button>
                  }
                />
                <AlertDialogContent>
                  <AlertDialogHeader>
                    <AlertDialogTitle>清空项目日志？</AlertDialogTitle>
                    <AlertDialogDescription>
                      将删除「{project?.name}」下的全部日志运行与条目，此操作不可撤销。
                    </AlertDialogDescription>
                  </AlertDialogHeader>
                  <AlertDialogFooter>
                    <AlertDialogCancel>取消</AlertDialogCancel>
                    <AlertDialogAction
                      onClick={() => void handleClearProject()}
                      disabled={clearProjectLogs.isPending}
                    >
                      确认清空
                    </AlertDialogAction>
                  </AlertDialogFooter>
                </AlertDialogContent>
              </AlertDialog>
            }
          />
        }
      />
      <div className="p-4 md:p-6 space-y-6">
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
          <Input placeholder="run_id" {...runIdField} />
          <Input placeholder="运行 source" {...sourceField} />
          <Input
            type="datetime-local"
            value={fromFilter}
            onChange={(e) =>
              updateSearchParams({ from_local: e.target.value || null }, true)
            }
          />
          <Input
            type="datetime-local"
            value={toFilter}
            onChange={(e) =>
              updateSearchParams({ to_local: e.target.value || null }, true)
            }
          />
          <ResetFiltersButton
            onReset={handleResetFilters}
            disabled={!canResetFilters}
            className="col-span-full justify-self-end"
          />
        </div>

        {runsLoading ? (
          <div className="space-y-3">
            {Array.from({ length: 5 }).map((_, i) => (
              <Skeleton key={i} className="h-24 w-full rounded-lg" />
            ))}
          </div>
        ) : runsError ? (
          <Card>
            <CardContent className="flex flex-col items-center justify-center gap-2 py-16 text-destructive">
              <p className="text-sm">加载运行失败，请稍后重试</p>
            </CardContent>
          </Card>
        ) : runs.length === 0 ? (
          <Card>
            <CardContent className="flex flex-col items-center justify-center gap-2 py-16 text-muted-foreground">
              <Inbox className="h-10 w-10 opacity-40" />
              <p className="text-sm">暂无匹配的日志运行</p>
            </CardContent>
          </Card>
        ) : (
          <div className="space-y-3" data-testid="log-run-list">
            {runs.map((run) => (
              <Card
                key={run.run_id}
                className="transition-all hover:border-primary/50 hover:shadow-sm"
              >
                <CardContent className="p-4">
                  <div className="flex flex-wrap items-start gap-3">
                    <Link
                      to={`/projects/${projectId}/logs/${run.run_id}`}
                      className="group min-w-0 flex-1 space-y-1"
                    >
                      <p className="whitespace-pre-wrap text-sm font-medium group-hover:text-primary">
                        {run.description || "（无说明）"}
                      </p>
                      <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
                        <span>{run.entry_count} 条</span>
                        <span className="font-mono">run:{run.run_id}</span>
                        {run.source && <span>src:{run.source}</span>}
                        <span>最近 {formatTime(run.last_entry_at)}</span>
                      </div>
                    </Link>
                    <div className="flex items-center gap-1">
                      <Button
                        variant="ghost"
                        size="sm"
                        className="h-7"
                        title={run.run_id}
                        onClick={() =>
                          void copyWithToast(run.run_id, "已复制运行 ID")
                        }
                      >
                        <Copy className="h-3.5 w-3.5" />
                        复制运行 ID
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        className="h-7 text-destructive"
                        disabled={deleteRun.isPending}
                        onClick={() => setPendingDeleteRunId(run.run_id)}
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                        删除
                      </Button>
                    </div>
                  </div>
                </CardContent>
              </Card>
            ))}
          </div>
        )}

        {totalPages > 1 && (
          <div className="flex items-center justify-between">
            <p className="text-sm text-muted-foreground">
              共 {total} 次运行，第 {page} / {totalPages} 页
            </p>
            <div className="flex items-center gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={page <= 1}
                onClick={() =>
                  updateSearchParams({ page: String(page - 1) })
                }
              >
                <ChevronLeft className="h-4 w-4" />
                上一页
              </Button>
              <Button
                variant="outline"
                size="sm"
                disabled={page >= totalPages}
                onClick={() =>
                  updateSearchParams({ page: String(page + 1) })
                }
              >
                下一页
                <ChevronRight className="h-4 w-4" />
              </Button>
            </div>
          </div>
        )}
      </div>

      <AlertDialog
        open={pendingDeleteRunId != null}
        onOpenChange={(open) => {
          if (!open) setPendingDeleteRunId(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除该运行日志？</AlertDialogTitle>
            <AlertDialogDescription>
              将删除该运行及其全部日志条目，此操作不可撤销。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => void handleDeleteRun(pendingDeleteRunId!)}
              disabled={deleteRun.isPending || pendingDeleteRunId == null}
            >
              确认删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
