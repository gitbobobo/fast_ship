import { useEffect, useMemo, useRef } from "react";
import { useDroppable } from "@dnd-kit/core";
import { Loader2 } from "lucide-react";
import { cn } from "@/lib/utils";
import {
  useInfiniteBoardIssues,
  useIssueFilterOptions,
} from "@/lib/hooks/use-issues";
import {
  type BoardIssueColumnContext,
} from "@/lib/issue-list-context";
import { COLUMNS, type ColumnId } from "@/routes/board/lib/utils";
import { getColumnScrollKey } from "@/routes/board/lib/board-scroll";
import {
  type BoardColumnLayout,
} from "@/routes/board/lib/column-layout";
import { usePersistedScroll } from "@/lib/hooks/use-persisted-scroll";
import { BoardIssueCard } from "./board-issue-card";
import {
  BoardColumnFilter,
  type BoardColumnFilterValue,
} from "./board-column-filter";
import { CloseAllDoneButton } from "./close-all-done-button";

export function BoardColumn({
  columnId,
  projectId,
  filter,
  onFilterChange,
  getIssueColumnContext,
  layout,
}: {
  columnId: ColumnId;
  projectId: string;
  /** 列筛选由 BoardPage 持有（受控），供卡片跳详情时编码来源上下文 */
  filter: BoardColumnFilterValue;
  onFilterChange: (next: BoardColumnFilterValue) => void;
  getIssueColumnContext?: (issue: Issue) => BoardIssueColumnContext | null;
  /** 由容器宽度算出的列宽与标题行数；未传时退回旧版 clamp 类兜底（页面实际总会传） */
  layout?: BoardColumnLayout | null;
}) {
  const column = COLUMNS.find((c) => c.id === columnId)!;

  const { data: filterOptionsData } = useIssueFilterOptions(projectId);
  const labels = filterOptionsData?.labels ?? [];

  const { setNodeRef, isOver } = useDroppable({
    id: column.id,
    data: { type: "column", column },
  });

  const {
    data,
    fetchNextPage,
    hasNextPage,
    isFetchingNextPage,
    isLoading,
  } = useInfiniteBoardIssues(projectId, column.statusValue, {
    label: filter.label || undefined,
    source: filter.source === "all" ? undefined : filter.source,
  });

  const issues = useMemo(
    () => data?.pages.flatMap((page) => page.items) ?? [],
    [data],
  );

  const total = data?.pages[0]?.total ?? 0;

  const sentinelRef = useRef<HTMLDivElement>(null);
  const columnScrollKey = getColumnScrollKey(projectId, columnId, filter);
  const listScrollRef = usePersistedScroll<HTMLDivElement>(columnScrollKey, {
    ready: !isLoading,
  });

  useEffect(() => {
    if (!hasNextPage) return;
    const el = sentinelRef.current;
    if (!el) return;

    const observer = new IntersectionObserver(
      ([entry]) => {
        if (entry.isIntersecting && hasNextPage && !isFetchingNextPage) {
          fetchNextPage();
        }
      },
      { rootMargin: "100px" },
    );
    observer.observe(el);
    return () => observer.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  return (
    <div
      ref={setNodeRef}
      style={
        layout ? { width: layout.columnWidth, flex: "0 0 auto" } : undefined
      }
      className={cn(
        // 传入 layout 时列宽由它决定（不再拉伸）；未传时退回旧版 clamp 类——
        // 这是组件层的兜底能力，页面实际总会传
        layout
          ? "flex flex-col rounded-lg border bg-muted/20 transition-colors"
          : "flex min-w-[280px] max-w-[320px] flex-1 flex-col rounded-lg border bg-muted/20 transition-colors",
        isOver && "bg-muted/50 ring-2 ring-primary/20",
      )}
    >
      <div className="flex items-center justify-between border-b px-3 py-2.5">
        <div className="flex items-center gap-2">
          <h3 className="text-sm font-semibold">{column.label}</h3>
          <span className="inline-flex h-5 min-w-5 items-center justify-center rounded-full bg-muted px-1.5 text-xs font-medium text-muted-foreground">
            {total}
          </span>
        </div>
        <div className="flex items-center gap-1">
          <BoardColumnFilter
            labels={labels}
            value={filter}
            onChange={onFilterChange}
          />
          {column.id === "done" && !isLoading && total > 0 && (
            <CloseAllDoneButton projectId={projectId} />
          )}
        </div>
      </div>

      <div
        ref={listScrollRef}
        className="flex-1 space-y-2 overflow-y-auto p-2.5"
      >
        {isLoading ? (
          Array.from({ length: 3 }).map((_, i) => (
            <div
              key={i}
              className="h-24 animate-pulse rounded-md border bg-muted/50"
            />
          ))
        ) : issues.length === 0 ? (
          <div className="flex h-24 items-center justify-center rounded-md border border-dashed text-xs text-muted-foreground">
            暂无问题
          </div>
        ) : (
          <>
            {issues.map((issue) => (
              <BoardIssueCard
                key={issue.id}
                issue={issue}
                getColumnContext={getIssueColumnContext}
                titleLineClamp={layout?.titleLineClamp}
              />
            ))}
            {hasNextPage && (
              <div ref={sentinelRef} className="flex justify-center py-2">
                {isFetchingNextPage && (
                  <Loader2 className="h-4 w-4 animate-spin text-muted-foreground" />
                )}
              </div>
            )}
          </>
        )}
      </div>
    </div>
  );
}
