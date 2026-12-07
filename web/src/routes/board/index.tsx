import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useState,
} from "react";
import {
  Link,
} from "react-router";
import {
  DndContext,
  DragOverlay,
  pointerWithin,
  type DragEndEvent,
  type DragStartEvent,
} from "@dnd-kit/core";
import { Plus } from "lucide-react";
import { Header } from "@/components/layout/header";
import { HeaderActions } from "@/components/layout/header-actions";
import { Button } from "@/components/ui/button";
import { useUpdateIssueWorkflowStatus } from "@/lib/hooks/use-issues";
import { toast } from "sonner";
import {
  ProjectBreadcrumb,
  ProjectPageGate,
} from "@/components/projects/project-page-chrome";
import {
  COLUMNS,
  type ColumnId,
  getColumnStatusValue,
  getBoardWorkflowStatusParam,
} from "@/routes/board/lib/utils";
import { usePersistedScroll } from "@/lib/hooks/use-persisted-scroll";
import {
  BOARD_COLUMN_GAP_PX,
  type BoardColumnLayout,
  computeBoardColumnLayout,
} from "@/routes/board/lib/column-layout";
import {
  type BoardIssueColumnContext,
} from "@/lib/issue-list-context";
import { BoardColumn } from "@/routes/board/components/board-column";
import {
  DEFAULT_BOARD_COLUMN_FILTER,
  type BoardColumnFilterValue,
} from "@/routes/board/components/board-column-filter";
import { RecommendedIssuesButton } from "@/routes/board/components/recommended-issues-button";
import {
  BoardIssueCardOverlay,
} from "@/routes/board/components/board-issue-card";

function createDefaultColumnFilters(): Record<ColumnId, BoardColumnFilterValue> {
  return Object.fromEntries(
    COLUMNS.map((column) => [column.id, DEFAULT_BOARD_COLUMN_FILTER]),
  ) as Record<ColumnId, BoardColumnFilterValue>;
}

export default function BoardPage() {
  // 项目上下文只认路径：列表加载中先渲染占位（冷启动无效 ID 不给数据请求窗口），
  // 确认无效整页空态，其余放行（列表查询失败交给页面自身兜底）
  return (
    <ProjectPageGate>
      {({ projectId, project }) => (
        <BoardPageContent projectId={projectId} project={project} />
      )}
    </ProjectPageGate>
  );
}

function BoardPageContent({
  projectId,
  project,
}: {
  projectId: string;
  project: Project | undefined;
}) {

  const [activeIssue, setActiveIssue] = useState<Issue | null>(null);

  // 各列筛选提升到页面持有：卡片跳详情时要按所在列编码来源上下文；项目切换时重置
  const [columnFilters, setColumnFilters] = useState<Record<ColumnId, BoardColumnFilterValue>>(
    createDefaultColumnFilters,
  );
  useEffect(() => {
    setColumnFilters(createDefaultColumnFilters());
  }, [projectId]);

  const handleColumnFilterChange = useCallback(
    (columnId: ColumnId, next: BoardColumnFilterValue) => {
      setColumnFilters((prev) => ({ ...prev, [columnId]: next }));
    },
    [],
  );

  /** 列 = issue.internal_meta?.workflow_status 对应列；列未知（含数据未加载）返回 null */
  const getIssueColumnContext = useCallback(
    (issue: Issue): BoardIssueColumnContext | null => {
      const column = COLUMNS.find(
        (c) => c.statusValue === (issue.internal_meta?.workflow_status ?? ""),
      );
      if (!column) {
        return null;
      }
      const workflowStatusParam = getBoardWorkflowStatusParam(column.statusValue);
      if (!workflowStatusParam) {
        return null;
      }
      const filter = columnFilters[column.id] ?? DEFAULT_BOARD_COLUMN_FILTER;
      return {
        workflowStatus: workflowStatusParam,
        label: filter.label,
        source: filter.source,
      };
    },
    [columnFilters],
  );

  const updateWorkflowStatus = useUpdateIssueWorkflowStatus();

  const handleDragStart = useCallback((event: DragStartEvent) => {
    setActiveIssue(event.active.data.current?.issue ?? null);
  }, []);

  const handleDragEnd = useCallback(
    async (event: DragEndEvent) => {
      const { over } = event;
      const issue = event.active.data.current?.issue;
      setActiveIssue(null);
      if (!issue) return;
      if (!over) return;
      if (over.data.current?.type !== "column") return;

      const columnId = over.id as ColumnId;
      const currentStatus = issue.internal_meta?.workflow_status ?? "";
      const targetStatus = getColumnStatusValue(columnId);

      if (currentStatus === targetStatus) return;

      try {
        await updateWorkflowStatus.mutateAsync({
          issueId: issue.id,
          projectId: issue.project_id,
          workflow_status: targetStatus,
        });
        toast.success("状态已更新");
      } catch {
        toast.error("状态更新失败");
      }
    },
    [updateWorkflowStatus],
  );

  // projectId 来自路径，挂载即可恢复横向滚动位置，无需等项目列表
  const boardScrollRef = usePersistedScroll<HTMLDivElement>(
    `board-x:${projectId}`,
    { ready: true, axis: "left" },
  );

  // 观测看板滚动容器的 clientWidth，列宽与标题行数由此驱动（见 computeBoardColumnLayout）。
  // 节点挂载后 update() 同步读一次 clientWidth（测试环境读到 0，走 compact 档保底），
  // 之后由 ResizeObserver 持续跟进；boardLayout 为 null 仅出现在挂载前的极短窗口。
  const [boardNode, setBoardNode] = useState<HTMLDivElement | null>(null);
  const [containerWidth, setContainerWidth] = useState<number | null>(null);
  useLayoutEffect(() => {
    if (!boardNode) return;
    const update = () => setContainerWidth(boardNode.clientWidth);
    update();
    const observer = new ResizeObserver(update);
    observer.observe(boardNode);
    return () => observer.disconnect();
  }, [boardNode]);

  const boardLayout = useMemo<BoardColumnLayout | null>(
    () => (containerWidth == null ? null : computeBoardColumnLayout(containerWidth)),
    [containerWidth],
  );

  // 合成 ref：横向滚动恢复与宽度观测共用同一个容器节点
  const setBoardContainer = useCallback(
    (el: HTMLDivElement | null) => {
      boardScrollRef(el);
      setBoardNode(el);
    },
    [boardScrollRef],
  );

  return (
    <div className="flex h-full flex-col">
      <Header
        title={<ProjectBreadcrumb section="看板" project={project} />}
        actions={
          <HeaderActions
            primary={
              <Button
                variant="outline"
                size="sm"
                render={
                  <Link
                    to={{
                      pathname: `/projects/${projectId}/issues/new`,
                    }}
                  />
                }
              >
                <Plus className="mr-1.5 h-3.5 w-3.5" />
                新建问题
              </Button>
            }
          />
        }
      />
      <div className="flex flex-1 flex-col overflow-hidden p-4 md:p-6">
        {/* 工具行：项目选择已上移侧边栏，这里只留推荐问题入口 */}
        <div className="mb-4 flex flex-wrap items-center gap-3">
          <RecommendedIssuesButton
            projectId={projectId}
            getIssueColumnContext={getIssueColumnContext}
          />
        </div>

        {/* Board */}
        <DndContext
          collisionDetection={pointerWithin}
          autoScroll={false}
          onDragStart={handleDragStart}
          onDragEnd={handleDragEnd}
        >
          {/* 列间距与 column-layout 公式共用 BOARD_COLUMN_GAP_PX：不用 tailwind gap 类，
              免得默认字号变化让实际间距漂移、在阈值附近多出横向滚动 */}
          <div
            ref={setBoardContainer}
            className="flex flex-1 overflow-x-auto py-1 pb-2"
            style={{ columnGap: BOARD_COLUMN_GAP_PX }}
          >
            {COLUMNS.map((column) => (
              <BoardColumn
                key={column.id}
                columnId={column.id}
                projectId={projectId}
                filter={columnFilters[column.id] ?? DEFAULT_BOARD_COLUMN_FILTER}
                onFilterChange={(next) => handleColumnFilterChange(column.id, next)}
                getIssueColumnContext={getIssueColumnContext}
                layout={boardLayout}
              />
            ))}
          </div>
          <DragOverlay dropAnimation={null}>
            {activeIssue ? (
              <BoardIssueCardOverlay
                issue={activeIssue}
                titleLineClamp={boardLayout?.titleLineClamp}
              />
            ) : null}
          </DragOverlay>
        </DndContext>
      </div>
    </div>
  );
}
