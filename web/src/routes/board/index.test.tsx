import { act, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/lib/copy", () => ({ copyWithToast: vi.fn() }));

vi.mock("@/lib/hooks/use-projects", () => ({
  useProjects: () => ({
    data: {
      items: [
        {
          id: "project-1",
          name: "musiver",
        },
      ],
    },
    isLoading: false,
  }),
}));

vi.mock("@/lib/hooks/use-issues", () => ({
  useInfiniteBoardIssues: () => ({
    data: {
      pages: [
        {
          items: [
            {
              id: "issue-1",
              project_id: "project-1",
              source: "internal",
              sequence_number: 1,
              reference: "INT-1",
              state: "open",
              state_reason: "",
              title: "预览选择提示",
              body: "",
              body_html: "",
              author: { login: "alice", avatar_url: "" },
              unread_comments_count: 0,
              closed_at: null,
              created_at: "2026-08-22T00:00:00Z",
              updated_at: "2026-08-22T00:00:00Z",
              internal_meta: {
                workflow_status: "",
                progress_percent: null,
                checklist_total: 0,
                checklist_done: 0,
                labels: [],
              },
            } satisfies Issue,
          ],
          total: 1,
          page: 1,
          page_size: 20,
        },
      ],
    },
    fetchNextPage: vi.fn(),
    hasNextPage: false,
    isFetchingNextPage: false,
    isLoading: false,
  }),
  useIssueFilterOptions: () => ({ data: { labels: [] } }),
  useUpdateIssueWorkflowStatus: () => ({ mutateAsync: vi.fn() }),
}));

vi.mock("@/lib/hooks/use-recommendations", () => ({
  useRecommendations: () => ({
    data: { items: [] },
    isLoading: false,
    isError: false,
  }),
  useDeferRecommendation: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useRestoreRecommendation: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useRemoveRecommendation: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));

vi.mock("@/lib/hooks/use-issue-prompt", () => ({
  useIssuePromptList: () => [
    {
      id: "default",
      name: "默认",
      content: "请处理此问题",
    },
  ],
}));

vi.mock("@/routes/board/components/close-all-done-button", () => ({
  CloseAllDoneButton: () => null,
}));

// Header 渲染通知铃（INT-90）：本文件不关心通知数据，mock 其钩子。
vi.mock("@/lib/hooks/use-notifications", () => ({
  NOTIFICATION_UNREAD_POLL_MS: 30000,
  useNotifications: vi.fn(() => ({ data: [] })),
  useUnreadNotificationCount: vi.fn(() => ({ data: 0 })),
  useMarkNotificationRead: vi.fn(() => ({ mutate: vi.fn(), mutateAsync: vi.fn() })),
  useMarkAllNotificationsRead: vi.fn(() => ({ mutate: vi.fn(), mutateAsync: vi.fn() })),
}));

vi.mock("@dnd-kit/core", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@dnd-kit/core")>();
  return {
    ...actual,
    useDraggable: () => ({
      attributes: {},
      listeners: {},
      setNodeRef: vi.fn(),
      transform: null,
      isDragging: false,
    }),
    useDroppable: () => ({
      setNodeRef: vi.fn(),
      isOver: false,
    }),
  };
});

async function renderBoardPage() {
  const { default: BoardPage } = await import("@/routes/board/index");
  return render(
    <MemoryRouter initialEntries={["/projects/project-1/board"]}>
      <Routes>
        <Route path="/projects/:id/board" element={<BoardPage />} />
      </Routes>
    </MemoryRouter>,
  );
}

// 多选只服务于批量复制，随其移除：看板不再出现多选开关、勾选框与批量工具栏。
describe("BoardPage without multi-select", () => {
  beforeEach(() => {
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        observe() {}
        disconnect() {}
        unobserve() {}
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("renders issues and keeps no multi-select affordance even while Control is held", async () => {
    await renderBoardPage();

    expect(screen.getAllByText("INT-1").length).toBeGreaterThan(0);
    expect(
      screen.queryByRole("button", { name: /多选/ }),
    ).not.toBeInTheDocument();
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument();
    expect(screen.queryByText(/已选/)).not.toBeInTheDocument();

    fireEvent.keyDown(window, { key: "Control", ctrlKey: true });
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument();
  });
});

// 列宽与标题行数由看板滚动容器的 clientWidth 驱动（INT-248）。这里 stub 一个
// 可手动触发回调的 ResizeObserver，覆盖「容器变宽 → 列宽与标题行数跟着变」
// 的页面级回归；clientWidth 用原型 getter 注入（happy-dom 没有布局引擎）。
describe("BoardPage column layout tracks container resize", () => {
  const originalClientWidth = Object.getOwnPropertyDescriptor(
    HTMLElement.prototype,
    "clientWidth",
  );
  const observers: { callback: ResizeObserverCallback }[] = [];
  let boardClientWidth = 1328;

  class ManualResizeObserver {
    callback: ResizeObserverCallback;
    constructor(callback: ResizeObserverCallback) {
      this.callback = callback;
      observers.push(this);
    }
    observe() {}
    unobserve() {}
    disconnect() {}
  }

  function triggerResize() {
    act(() => {
      for (const observer of observers) {
        observer.callback([], observer as unknown as ResizeObserver);
      }
    });
  }

  beforeEach(() => {
    boardClientWidth = 1328;
    observers.length = 0;
    vi.stubGlobal("ResizeObserver", ManualResizeObserver);
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        observe() {}
        disconnect() {}
        unobserve() {}
      },
    );
    Object.defineProperty(HTMLElement.prototype, "clientWidth", {
      configurable: true,
      get: () => boardClientWidth,
    });
  });

  afterEach(() => {
    if (originalClientWidth) {
      Object.defineProperty(
        HTMLElement.prototype,
        "clientWidth",
        originalClientWidth,
      );
    } else {
      Reflect.deleteProperty(HTMLElement.prototype, "clientWidth");
    }
    vi.unstubAllGlobals();
  });

  it("grows columns from 320px to 400px and titles from two to three lines after the container widens", async () => {
    await renderBoardPage();

    const boardScroller = document.querySelector(
      "div.overflow-x-auto",
    ) as HTMLElement;
    const columnWidths = () =>
      Array.from(boardScroller.children).map(
        (el) => (el as HTMLElement).style.width,
      );

    // W=1328：compact 档，四列各 320px，标题两行
    expect(columnWidths()).toEqual(["320px", "320px", "320px", "320px"]);
    const titleName = "INT-1 预览选择提示";
    expect(screen.getAllByRole("link", { name: titleName })).toHaveLength(4);
    for (const link of screen.getAllByRole("link", { name: titleName })) {
      expect(link).toHaveClass("line-clamp-2");
      expect(link).not.toHaveClass("line-clamp-3");
    }

    // 容器变宽到 1648：observer 回调后进入 wide 档，四列各 400px，标题三行
    boardClientWidth = 1648;
    triggerResize();

    expect(columnWidths()).toEqual(["400px", "400px", "400px", "400px"]);
    for (const link of screen.getAllByRole("link", { name: titleName })) {
      expect(link).toHaveClass("line-clamp-3");
      expect(link).not.toHaveClass("line-clamp-2");
    }
  });
});
