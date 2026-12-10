import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { CodeChangesCard } from "@/components/dashboard/code-changes-card";
import type { components } from "@/types/api.gen";

type CodeChangesRepo = components["schemas"]["DashboardCodeChangesRepo"];
type CodeChangeProject = components["schemas"]["DashboardCodeChangeProject"];

/** 固定 30 天（UTC 日）；entries 按「第几天 → [新增, 删除]」填非零日。 */
function daily(entries: Record<number, [number, number]>) {
  return Array.from({ length: 30 }, (_, index) => ({
    date: `2026-05-${String(index + 1).padStart(2, "0")}`,
    additions: entries[index]?.[0] ?? 0,
    deletions: entries[index]?.[1] ?? 0,
  }));
}

function repo(
  repoKey: string,
  entries: Record<number, [number, number]>,
): CodeChangesRepo {
  return { repo_key: repoKey, status: "ready", daily: daily(entries) };
}

function project(
  overrides: Partial<CodeChangeProject> & { project_id: string },
): CodeChangeProject {
  return { project_name: `项目 ${overrides.project_id}`, ...overrides };
}

describe("CodeChangesCard", () => {
  it("卡头显示合计 +X / −Y、日均与「含注释与空行」标注", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", repo_key: "gh/fjbobo/web" })],
          repos: [
            repo("gh/fjbobo/web", { 0: [30, 0], 1: [0, 10], 2: [3, 0] }),
          ],
        }}
      />,
    );

    // 合计 30 天窗口：+33 / −10（坐标轴极值标签同串，限定卡头范围取）
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+33")).toBeInTheDocument();
    expect(within(totals).getByText("−10")).toBeInTheDocument();
    // 日均一位小数：33/30≈1.1、10/30≈0.3
    expect(within(totals).getByText("日均 +1.1 / −0.3")).toBeInTheDocument();
    // 与「代码规模」卡（仅代码行）的口径区分
    expect(
      screen.getByText("近 30 天 · 物理行（含注释与空行） · UTC 日"),
    ).toBeInTheDocument();
  });

  it("失败的仓库不参与「全部」合计（旧序列不算数）", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", repo_key: "gh/fjbobo/web" }),
            project({
              project_id: "p2",
              unavailable_reason: "克隆失败：认证被拒绝",
            }),
          ],
          repos: [
            repo("gh/fjbobo/web", { 0: [5, 0] }),
            {
              repo_key: "gh/fjbobo/broken",
              status: "failed",
              daily: daily({ 0: [100, 0] }),
            },
          ],
        }}
      />,
    );

    // 失败仓保留着上一轮的序列，但下拉里它是不可选的，合计不能偷偷算它
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+5")).toBeInTheDocument();
    expect(within(totals).queryByText("+105")).not.toBeInTheDocument();
  });

  it("仓库都在但一个都没采集成功：0 不当读数，也不说成「没绑定」", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", unavailable_reason: "克隆失败" })],
          repos: [
            {
              repo_key: "gh/fjbobo/broken",
              status: "failed",
              daily: daily({ 0: [7, 3] }),
            },
          ],
        }}
      />,
    );

    expect(screen.queryByTestId("code-changes-totals")).not.toBeInTheDocument();
    // 项目确实绑了仓库、只是没采集成功：说「没绑定」会把人引去重新绑定
    expect(screen.getByText("暂无可用采集数据")).toBeInTheDocument();
    expect(
      screen.queryByText("暂无已绑定代码仓的项目"),
    ).not.toBeInTheDocument();
  });

  it("零不写正负号：没有删除时不出现 −0 / −0.0", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", repo_key: "gh/fjbobo/web" })],
          repos: [repo("gh/fjbobo/web", { 0: [10, 0] })],
        }}
      />,
    );

    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+10")).toBeInTheDocument();
    // 删除侧 0 不带负号
    expect(within(totals).getByText("0")).toBeInTheDocument();
    expect(within(totals).queryByText("−0")).not.toBeInTheDocument();
    expect(within(totals).queryByText(/−0\.0/)).not.toBeInTheDocument();
    expect(within(totals).getByText("日均 +0.3")).toBeInTheDocument();
  });

  it("「全部」下若有不 ready 的仓库，明说未计入合计", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", repo_key: "gh/fjbobo/web" }),
            project({ project_id: "p2", unavailable_reason: "克隆失败" }),
          ],
          repos: [
            repo("gh/fjbobo/web", { 0: [5, 0] }),
            {
              repo_key: "gh/fjbobo/broken",
              status: "failed",
              daily: daily({ 0: [100, 0] }),
            },
          ],
        }}
      />,
    );

    // 合计只含 ready，且必须告诉用户少算了谁
    expect(screen.getByTestId("code-changes-totals")).toHaveTextContent("+5");
    // pending/cloning/too_large 都不是「失败」，统一说「尚未采集成功」
    expect(
      screen.getByText(/2 个代码库中 1 个尚未采集成功/),
    ).toBeInTheDocument();
    expect(screen.getByText(/未计入合计/)).toBeInTheDocument();
  });

  it("没有任何代码库序列时不渲染死下拉", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", unavailable_reason: "未绑定代码仓" })],
          repos: [],
        }}
      />,
    );

    expect(screen.queryByLabelText("选择项目")).not.toBeInTheDocument();
    expect(screen.getByText("暂无已绑定代码仓的项目")).toBeInTheDocument();
  });

  it("柱图新增向上、删除向下，共享同一比例尺", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", repo_key: "gh/fjbobo/web" })],
          repos: [
            repo("gh/fjbobo/web", { 0: [10, 0], 1: [0, 4], 2: [6, 2] }),
          ],
        }}
      />,
    );

    const chart = screen.getByRole("img", { name: "diverging column chart" });
    expect(chart).toBeInTheDocument();
    // 非零日才画柱：2 个新增柱 + 2 个删除柱
    const adds = chart.querySelectorAll('rect[data-dir="add"]');
    const dels = chart.querySelectorAll('rect[data-dir="del"]');
    expect(adds).toHaveLength(2);
    expect(dels).toHaveLength(2);
    // 同一比例尺：新增 10 的柱高于删除 4 的柱（10 > 2.5×4）
    const addHeight = parseFloat(adds[0].getAttribute("height") ?? "0");
    const delHeight = parseFloat(dels[0].getAttribute("height") ?? "0");
    expect(addHeight).toBeGreaterThan(delHeight);
    // 删除柱起点在零线上（y 更大）：上下分列不重叠
    expect(parseFloat(dels[0].getAttribute("y") ?? "0")).toBeGreaterThan(
      parseFloat(adds[0].getAttribute("y") ?? "0"),
    );
    // 零值日不画柱
    expect(chart.querySelectorAll("rect")).toHaveLength(4);
  });

  it("下拉默认「全部」，未绑定项目禁用并注明原因", async () => {
    const user = userEvent.setup();
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", repo_key: "gh/fjbobo/web" }),
            project({
              project_id: "p2",
              unavailable_reason: "未绑定代码仓",
            }),
          ],
          repos: [repo("gh/fjbobo/web", { 0: [5, 5] })],
        }}
      />,
    );

    expect(screen.getByRole("combobox", { name: "选择项目" })).toHaveTextContent(
      "全部",
    );

    await user.click(screen.getByRole("combobox", { name: "选择项目" }));
    const disabled = await screen.findByRole("option", {
      name: /项目 p2/,
    });
    expect(disabled).toHaveAttribute("data-disabled");
    expect(disabled).toHaveTextContent("未绑定代码仓");
  });

  it("选中项目后按其 repo_key 切换数据", async () => {
    const user = userEvent.setup();
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", project_name: "Web 前端", repo_key: "gh/fjbobo/web" }),
            project({ project_id: "p2", project_name: "Go 服务", repo_key: "gh/fjbobo/server" }),
          ],
          repos: [
            repo("gh/fjbobo/web", { 0: [100, 0] }),
            repo("gh/fjbobo/server", { 0: [0, 20] }),
          ],
        }}
      />,
    );

    const trigger = screen.getByRole("combobox", { name: "选择项目" });
    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "Web 前端" }));
    expect(trigger).toHaveTextContent("Web 前端");
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+100")).toBeInTheDocument();
    expect(within(totals).queryByText("−20")).not.toBeInTheDocument();

    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "Go 服务" }));
    expect(within(totals).getByText("−20")).toBeInTheDocument();
    expect(within(totals).queryByText("+100")).not.toBeInTheDocument();
  });

  it("选中项失去绑定后，空图说「没有可用的采集数据」且不出 0 / 0", async () => {
    const user = userEvent.setup();
    const projects: CodeChangeProject[] = [
      project({ project_id: "p1", project_name: "Web 前端", repo_key: "gh/fjbobo/web" }),
      project({ project_id: "p2", project_name: "Go 服务", repo_key: "gh/fjbobo/server" }),
    ];
    const web = repo("gh/fjbobo/web", { 0: [10, 2] });
    const server = repo("gh/fjbobo/server", { 0: [3, 0] });
    const { rerender } = render(
      <CodeChangesCard changes={{ projects, repos: [web, server] }} />,
    );

    const trigger = screen.getByRole("combobox", { name: "选择项目" });
    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "Go 服务" }));
    expect(screen.getByTestId("code-changes-totals")).toHaveTextContent("+3");

    // 绑定被摘掉：后端把 repo_key 置空、给出原因，序列也不再返回
    rerender(
      <CodeChangesCard
        changes={{
          projects: [
            projects[0],
            project({
              project_id: "p2",
              project_name: "Go 服务",
              unavailable_reason: "未绑定代码仓",
            }),
          ],
          repos: [web],
        }}
      />,
    );

    expect(
      screen.getByText("该项目当前没有可用的采集数据"),
    ).toBeInTheDocument();
    expect(screen.queryByText("近 30 天暂无代码变更")).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-changes-totals")).not.toBeInTheDocument();
  });

  it("选中项目后副标题写明本卡范围（下拉只筛这张卡）", async () => {
    const user = userEvent.setup();
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", project_name: "Web 前端", repo_key: "gh/fjbobo/web" }),
            project({ project_id: "p2", project_name: "Go 服务", repo_key: "gh/fjbobo/server" }),
          ],
          repos: [
            repo("gh/fjbobo/web", { 0: [10, 0] }),
            repo("gh/fjbobo/server", { 0: [3, 0] }),
          ],
        }}
      />,
    );

    // 默认「全部」时不写范围
    expect(screen.queryByText(/当前：/)).not.toBeInTheDocument();

    const trigger = screen.getByRole("combobox", { name: "选择项目" });
    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "Web 前端" }));
    expect(screen.getByText(/当前：Web 前端/)).toBeInTheDocument();
  });

  it("下拉顺序跟着页面给的 projectOrder（与代码规模卡同序）", async () => {
    const user = userEvent.setup();
    const projects: CodeChangeProject[] = [
      project({ project_id: "p1", project_name: "小仓", repo_key: "gh/fjbobo/small" }),
      project({ project_id: "p2", project_name: "坏仓库", repo_key: "gh/fjbobo/broken" }),
      project({ project_id: "p3", project_name: "大仓", repo_key: "gh/fjbobo/big" }),
      project({ project_id: "p4", project_name: "无仓库", unavailable_reason: "未绑定代码仓" }),
    ];
    render(
      <CodeChangesCard
        changes={{
          projects,
          repos: [
            repo("gh/fjbobo/small", { 0: [1, 0] }),
            { repo_key: "gh/fjbobo/broken", status: "failed", daily: daily({}) },
            repo("gh/fjbobo/big", { 0: [1, 0] }),
          ],
        }}
        // 页面按「代码规模」的行序给出：大的在前，没采集成功的沉底
        projectOrder={["p3", "p1", "p2", "p4"]}
      />,
    );

    await user.click(screen.getByRole("combobox", { name: "选择项目" }));
    const labels = (await screen.findAllByRole("option")).map((option) =>
      (option.textContent ?? "").trim(),
    );
    expect(labels[0]).toContain("全部");
    expect(labels[1]).toContain("大仓");
    expect(labels[2]).toContain("小仓");
    expect(labels[3]).toContain("坏仓库");
    expect(labels[4]).toContain("无仓库");
  });

  it("没有 projectOrder 时按项目名排，顺序仍然确定", async () => {
    const user = userEvent.setup();
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", project_name: "B 项目", repo_key: "gh/fjbobo/b" }),
            project({ project_id: "p2", project_name: "A 项目", repo_key: "gh/fjbobo/a" }),
          ],
          repos: [
            repo("gh/fjbobo/b", { 0: [1, 0] }),
            repo("gh/fjbobo/a", { 0: [1, 0] }),
          ],
        }}
      />,
    );

    await user.click(screen.getByRole("combobox", { name: "选择项目" }));
    const labels = (await screen.findAllByRole("option")).map((option) =>
      (option.textContent ?? "").trim(),
    );
    expect(labels[1]).toContain("A 项目");
    expect(labels[2]).toContain("B 项目");
  });

  it("共用仓库的项目选中后数据相同", async () => {
    const user = userEvent.setup();
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", project_name: "App A", repo_key: "gh/fjbobo/shared" }),
            project({ project_id: "p2", project_name: "App B", repo_key: "gh/fjbobo/shared" }),
          ],
          repos: [repo("gh/fjbobo/shared", { 0: [7, 2] })],
        }}
      />,
    );

    const trigger = screen.getByRole("combobox", { name: "选择项目" });
    await user.click(trigger);
    await user.click(await screen.findByRole("option", { name: "App B" }));
    // 同一 repo_key → 同一份数据，不因项目不同而翻倍
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+7")).toBeInTheDocument();
    expect(within(totals).getByText("−2")).toBeInTheDocument();
  });

  it("「全部」按 repo_key 去重合计", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [
            project({ project_id: "p1", repo_key: "gh/fjbobo/shared" }),
            project({ project_id: "p2", repo_key: "gh/fjbobo/shared" }),
          ],
          // repos 契约上已去重：两个项目共用仓库只出现一条序列
          repos: [repo("gh/fjbobo/shared", { 0: [10, 4] })],
        }}
      />,
    );

    // 若按项目重复合计会得到 +20/−8；去重后应只有一份
    const totals = screen.getByTestId("code-changes-totals");
    expect(within(totals).getByText("+10")).toBeInTheDocument();
    expect(within(totals).getByText("−4")).toBeInTheDocument();
    expect(within(totals).queryByText("+20")).not.toBeInTheDocument();
  });

  it("全部零变更时图表转空状态，日均整段隐藏", () => {
    render(
      <CodeChangesCard
        changes={{
          projects: [project({ project_id: "p1", repo_key: "gh/fjbobo/web" })],
          repos: [repo("gh/fjbobo/web", {})],
        }}
      />,
    );

    expect(screen.getByText("近 30 天暂无代码变更")).toBeInTheDocument();
    expect(screen.queryByRole("img", { name: "diverging column chart" })).not
      .toBeInTheDocument();
    expect(screen.queryByText(/^日均 /)).not.toBeInTheDocument();
  });

  it("complete=false 显示暂不可用，下拉与图表一并不渲染", () => {
    render(
      <CodeChangesCard
        changes={{
          complete: false,
          projects: [project({ project_id: "p1", repo_key: "gh/fjbobo/web" })],
          repos: [repo("gh/fjbobo/web", { 0: [99, 99] })],
        }}
      />,
    );

    expect(screen.getByText("暂不可用")).toBeInTheDocument();
    // 降级载荷的 daily 是清零占位，卡头合计不出数字
    expect(screen.queryByText("+99")).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    expect(screen.queryByRole("img", { name: "diverging column chart" })).not
      .toBeInTheDocument();
  });
});
