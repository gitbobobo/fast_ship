import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  render,
  screen,
  within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { vi } from "vitest";
import { useDashboardOverview } from "@/lib/hooks/use-dashboard";
import type { components } from "@/types/api.gen";

vi.mock("@/lib/hooks/use-dashboard", () => ({
  useDashboardOverview: vi.fn(),
}));

async function renderDashboardPage() {
  const { default: DashboardPage } = await import("@/routes/dashboard/index");
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  });

  return render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={["/dashboard"]}>
        <DashboardPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

function dailyResolvedWith(resolvedByIndex: Record<number, number>) {
  return Array.from({ length: 30 }, (_, index) => ({
    date: `2026-05-${String(index + 1).padStart(2, "0")}`,
    resolved_count: resolvedByIndex[index] ?? 0,
  }));
}

function codeChangesWith(
  overrides: Partial<components["schemas"]["DashboardCodeChanges"]> = {},
): components["schemas"]["DashboardCodeChanges"] {
  return {
    projects: [
      {
        project_id: "p1",
        project_name: "Web 前端",
        repo_key: "gh/fjbobo/web",
      },
      {
        project_id: "p2",
        project_name: "Go 服务",
        repo_key: "gh/fjbobo/server",
      },
    ],
    repos: [
      {
        repo_key: "gh/fjbobo/web",
        status: "ready",
        daily: dailyResolvedWith({ 0: 100 }).map((day, index) => ({
          date: day.date,
          additions: index === 0 ? 100 : 0,
          deletions: 0,
        })),
      },
      {
        repo_key: "gh/fjbobo/server",
        status: "ready",
        daily: dailyResolvedWith({}).map((day, index) => ({
          date: day.date,
          additions: 0,
          deletions: index === 1 ? 20 : 0,
        })),
      },
    ],
    ...overrides,
  };
}

describe("DashboardPage", () => {
  afterEach(() => {
    vi.clearAllMocks();
  });

  it("shows the daily average with a <0.1 floor and no trend arrow", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [
          { project_id: "p1", project_name: "Alpha App", open_issue_count: 0 },
        ],
        // 最近 7 天解决 1 条。
        daily_resolved: dailyResolvedWith({ 29: 1 }),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.getByText("日均 <0.1")).toBeInTheDocument();
    // 方向图标已移出本需求：不再对两周合计做涨跌判断。
    expect(screen.queryByRole("img", { name: /最近 7 天/ })).toBeNull();
    // 视觉 round1 V3：趋势线横向撑满（viewBox 比例单位 + preserveAspectRatio），
    // 线下带同色淡面积；有非零数据才画。
    const sparkline = screen.getByTestId("kpi-sparkline");
    expect(sparkline).toHaveAttribute("preserveAspectRatio", "none");
    expect(sparkline).toHaveClass("w-full");
    expect(sparkline.querySelector("polygon")).not.toBeNull();
    // round4 X5：sparkline 下方标窗口「近 7 天」，与卡标题「近 30 天」区分口径。
    expect(screen.getByText("近 7 天")).toBeInTheDocument();
    expect(screen.getByText("近 7 天")).toHaveClass("text-[11px]");
  });

  it("moves the tone color to the value and keeps the label row neutral (视觉 round1 V4)", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: dailyResolvedWith({ 29: 1 }),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    // 标签行固定中性色，不再继承 tone 色 + opacity（浅色底上对比度不达标）
    const label = screen.getByText("近 30 天已解决");
    expect(label.parentElement).toHaveClass("text-gray-700", "dark:text-gray-300");
    expect(label.parentElement).not.toHaveClass("opacity-70");
    // tone 色移到数值元素：已解决 > 0 → positive 绿
    const [resolvedValue] = screen
      .getAllByTestId("kpi-value")
      .filter((el) => el.textContent === "1");
    expect(resolvedValue).toHaveClass(
      "text-emerald-700",
      "dark:text-emerald-400",
    );
  });

  it("hides stale header numbers when cached data is followed by a failed refetch", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [
          { project_id: "p1", project_name: "Alpha App", open_issue_count: 3 },
        ],
        daily_resolved: dailyResolvedWith({ 29: 2 }),
        code_scale: {
          total_code_lines: 1200,
          repos: [
            {
              repo_key: "gh/fjbobo/web",
              owner: "fjbobo",
              repo: "web",
              project_ids: ["p1"],
              project_names: ["Alpha App"],
              code_lines: 1200,
              languages: [],
              status: "ready",
            },
          ],
        },
      },
      isLoading: false,
      isError: true,
      refetch: vi.fn(),
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.getByRole("alert")).toHaveTextContent("仪表盘数据加载失败");
    // 缓存里的旧数字不能被当成当前状态展示。
    expect(screen.queryByText(/总计/)).not.toBeInTheDocument();
    expect(screen.queryByText(/^日均 /)).not.toBeInTheDocument();
    expect(screen.queryByText("Alpha App")).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "去创建项目" })).not.toBeInTheDocument();
    expect(
      screen.getAllByText("数据加载失败，请在上方重试。"),
    ).toHaveLength(2);
    // INT-250：右列两卡同受 unavailable 门禁，失败时连缓存一起不渲染
    expect(screen.queryByTestId("code-scale-card")).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-changes-card")).not.toBeInTheDocument();
  });

  it("renders open-issue and 30-day resolved chart sections", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [
          {
            project_id: "project-1",
            project_name: "Alpha App",
            open_issue_count: 2,
          },
          {
            project_id: "project-2",
            project_name: "Beta Console",
            open_issue_count: 1,
          },
        ],
        daily_resolved: [
          { date: "2026-05-11", resolved_count: 1 },
          { date: "2026-05-12", resolved_count: 0 },
          { date: "2026-05-13", resolved_count: 2 },
        ],
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(
      screen.getAllByText(/未解决问题|open issues|开放问题/i).length,
    ).toBeGreaterThan(0);
    // 视觉 round1 V7：图表卡标题与 KPI 卡区分——图表「每日已解决」/「近 30 天 · UTC 日」，KPI 保持「近 30 天已解决」
    expect(screen.getByText("每日已解决")).toBeInTheDocument();
    expect(screen.getByText("近 30 天 · UTC 日")).toBeInTheDocument();
    expect(screen.getByText("近 30 天已解决")).toBeInTheDocument();
    expect(screen.getByText("Alpha App")).toBeInTheDocument();
    expect(screen.getByText("Beta Console")).toBeInTheDocument();
    expect(screen.getAllByText("2").length).toBeGreaterThan(0);
    expect(screen.getAllByText("1").length).toBeGreaterThan(0);
    expect(screen.getAllByText("0").length).toBeGreaterThan(0);
  });

  it("renders empty-state placeholders with zero values", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: Array.from({ length: 30 }, (_, index) => ({
          date: `2026-05-${String(index + 1).padStart(2, "0")}`,
          resolved_count: 0,
        })),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(
      screen.getAllByText(/未解决问题|open issues|开放问题/i).length,
    ).toBeGreaterThan(0);
    // 视觉 round1 V7：KPI 卡标题保持，图表卡标题改为「每日已解决」
    expect(screen.getByText("每日已解决")).toBeInTheDocument();
    expect(screen.getByText("近 30 天 · UTC 日")).toBeInTheDocument();
    expect(screen.getByText("近 30 天已解决")).toBeInTheDocument();
    expect(screen.getAllByText("0").length).toBeGreaterThanOrEqual(2);
    // 每个图表只保留一个空状态，且带一个真实的配置入口。
    expect(screen.getAllByText("暂无已配置项目")).toHaveLength(1);
    expect(screen.getAllByText("暂无已解决问题数据")).toHaveLength(1);
    expect(screen.queryByText("暂无项目")).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "去创建项目" })).toHaveAttribute(
      "href",
      "/projects",
    );
    // 空数据时不画趋势图（也就不存在重复刻度与下降趋势图标）。
    expect(
      screen.queryByRole("img", { name: "stacked area chart" }),
    ).not.toBeInTheDocument();
    // 全零不画迷你趋势（视觉 round1 V3 保留原门禁）。
    expect(screen.queryByTestId("kpi-sparkline")).not.toBeInTheDocument();
    expect(screen.queryByText(/日均 0\.0/)).not.toBeInTheDocument();
  });

  it("styles the daily-resolved chart green with a 今日 axis marker (round4 X2/X7)", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: dailyResolvedWith({ 29: 2 }),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    // 页面 mock 不含 flow，唯一的 area 图即「每日已解决」。
    const charts = screen.getAllByRole("img", { name: "stacked area chart" });
    expect(charts).toHaveLength(1);
    // X2：单系列用第 1 颜色槽（绿），与流转效率卡的已解决同色。
    const path = charts[0].querySelector("path[stroke]");
    expect(path).toHaveAttribute("stroke", "oklch(0.65 0.18 150)");
    // X7：末点轴区标「今日」。
    expect(charts[0].textContent).toContain("今日");
  });

  it("shows a retryable error state instead of an empty account when the overview fails", async () => {
    const refetch = vi.fn();
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: undefined,
      isLoading: false,
      isError: true,
      refetch,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.getByRole("alert")).toHaveTextContent(
      "仪表盘数据加载失败",
    );
    const retry = screen.getByRole("button", { name: "重试" });
    retry.click();
    expect(refetch).toHaveBeenCalledTimes(1);
    // 请求失败不等于「没有项目」：不要给创建入口，也不要显示空状态文案。
    expect(
      screen.queryByRole("link", { name: "去创建项目" }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("暂无已配置项目")).not.toBeInTheDocument();
    expect(screen.queryByText("暂无已解决问题数据")).not.toBeInTheDocument();
    expect(
      screen.getAllByText("数据加载失败，请在上方重试。"),
    ).toHaveLength(2);
  });

  it("links the configured-projects KPI card to /projects", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [
          { project_id: "p1", project_name: "Alpha App", open_issue_count: 0 },
        ],
        daily_resolved: dailyResolvedWith({}),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(
      screen.getByRole("link", { name: /已配置项目/ }),
    ).toHaveAttribute("href", "/projects");
  });

  it("collapses the open-issues chart beyond top 10 and links rows to filtered issues", async () => {
    const projects = Array.from({ length: 13 }, (_, index) => ({
      project_id: `p${index}`,
      project_name: `Project ${index}`,
      open_issue_count: 13 - index,
    }));
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: projects,
        daily_resolved: dailyResolvedWith({}),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(
      screen.getByRole("link", { name: /Project 0/ }),
    ).toHaveAttribute("href", "/projects/p0/issues?state=open");
    expect(screen.getByText("其他 3 个项目共 6 条")).toBeInTheDocument();
    expect(screen.queryByText("Project 10")).not.toBeInTheDocument();
    expect(screen.getByText("13 个项目有开启问题")).toBeInTheDocument();
  });
});

describe("DashboardPage INT-250（代码规模 / 代码变更）", () => {
  afterEach(() => {
    vi.clearAllMocks();
  });

  it("右列渲染代码规模与代码变更，左列保持 KPI → 流转效率 → 图表", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [
          { project_id: "p1", project_name: "Alpha App", open_issue_count: 1 },
        ],
        daily_resolved: dailyResolvedWith({}),
        flow: {
          todo_count: 1,
          in_progress_count: 0,
          daily_created: [],
          cycle_time_by_project: [],
          backlog_age: { under_7d: 1, d7_to_30d: 0, over_30d: 0 },
        },
        code_scale: {
          total_code_lines: 1300,
          repos: [
            {
              repo_key: "gh/fjbobo/web",
              owner: "fjbobo",
              repo: "web",
              project_ids: ["p1"],
              project_names: ["Alpha App"],
              code_lines: 1300,
              languages: [
                { name: "TypeScript", code: 1000, comment: 40, blank: 60, files: 20 },
                { name: "CSS", code: 300, comment: 5, blank: 10, files: 4 },
              ],
              status: "ready",
            },
          ],
        },
        code_changes: codeChangesWith(),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    const scaleCard = screen.getByTestId("code-scale-card");
    const changesCard = screen.getByTestId("code-changes-card");
    // 右列顺序：代码规模在上、代码变更在下
    expect(
      scaleCard.compareDocumentPosition(changesCard) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(scaleCard).toHaveTextContent("Alpha App");
    expect(changesCard).toHaveTextContent(
      "近 30 天 · 物理行（含注释与空行） · UTC 日",
    );

    // 左列顺序（窄屏单列即按此 DOM 顺序）：KPI → 流转效率 → 图表
    const kpiValue = screen.getAllByTestId("kpi-value")[0];
    const flowCard = screen.getByTestId("flow-card");
    const openIssues = screen.getByText("开放问题");
    expect(
      kpiValue.compareDocumentPosition(flowCard) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      flowCard.compareDocumentPosition(openIssues) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    // 右列两张卡整体在左列图表之后（DOM 顺序即窄屏阅读顺序）
    expect(
      openIssues.compareDocumentPosition(scaleCard) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    // Hero：问候语不依赖数据可用性，也不再出现「N 件事等你处理」摘要句
    expect(screen.getByText(/查看今日项目概况/)).toBeInTheDocument();
    expect(screen.queryByText(/件事等你处理/)).not.toBeInTheDocument();
    // 被删除的三块在前端无残留
    expect(screen.queryByText("待我处理")).not.toBeInTheDocument();
    expect(screen.queryByText("AI 运行")).not.toBeInTheDocument();
    expect(screen.queryByText("发布节奏")).not.toBeInTheDocument();
  });

  it("overview 加载中不渲染右列两卡与流转效率", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      isLoading: true,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.queryByTestId("flow-card")).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-scale-card")).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-changes-card")).not.toBeInTheDocument();
  });

  it("块级降级显示暂不可用，不出清零数字与旧值", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: dailyResolvedWith({}),
        flow: {
          complete: false,
          todo_count: 0,
          in_progress_count: 0,
          daily_created: [],
          cycle_time_by_project: [],
          backlog_age: { under_7d: 0, d7_to_30d: 0, over_30d: 0 },
        },
        code_scale: {
          complete: false,
          total_code_lines: 99999,
          repos: [
            {
              repo_key: "gh/fjbobo/web",
              owner: "fjbobo",
              repo: "web",
              project_ids: ["p1"],
              project_names: ["Alpha App"],
              code_lines: 100,
              languages: [],
              status: "ready",
            },
          ],
        },
        code_changes: codeChangesWith({ complete: false }),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.getByTestId("flow-card")).toHaveTextContent("暂不可用");
    expect(screen.getByTestId("code-scale-card")).toHaveTextContent("暂不可用");
    expect(screen.getByTestId("code-changes-card")).toHaveTextContent("暂不可用");
    // 降级载荷里的总量是旧值占位，卡头不渲染
    expect(screen.queryByText("99,999 行")).not.toBeInTheDocument();
    // 降级块不渲染下拉与合计
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    expect(
      screen.queryByTestId("code-changes-totals"),
    ).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-scale-row")).not.toBeInTheDocument();
  });

  it("两卡的空态：无绑定代码仓项目与全零变更窗口", async () => {
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: dailyResolvedWith({}),
        code_scale: { total_code_lines: 0, repos: [] },
        code_changes: codeChangesWith({
          repos: [
            {
              repo_key: "gh/fjbobo/web",
              status: "ready",
              daily: dailyResolvedWith({}).map((day) => ({
                date: day.date,
                additions: 0,
                deletions: 0,
              })),
            },
          ],
        }),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    expect(screen.getByText("暂无已绑定代码仓的项目")).toBeInTheDocument();
    expect(screen.getByText("近 30 天暂无代码变更")).toBeInTheDocument();
  });

  it("页面内切换项目下拉后代码变更卡头随之更新", async () => {
    const user = userEvent.setup();
    vi.mocked(useDashboardOverview).mockReturnValue({
      data: {
        open_issues_by_project: [],
        daily_resolved: dailyResolvedWith({}),
        code_changes: codeChangesWith(),
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDashboardOverview>);

    await renderDashboardPage();

    const trigger = screen.getByRole("combobox", { name: "选择项目" });
    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "Go 服务" }));
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("−20")).toBeInTheDocument();
    expect(within(totals).queryByText("+100")).not.toBeInTheDocument();
  });
});
