import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { CodeScaleCard } from "@/components/dashboard/code-scale-card";
import type { components } from "@/types/api.gen";

type CodeScaleBlock = components["schemas"]["DashboardCodeScale"];
type CodeScaleRepo = components["schemas"]["DashboardCodeScaleRepo"];
type CodeLanguage = components["schemas"]["DashboardCodeLanguage"];

function repo(overrides: Partial<CodeScaleRepo> & { repo_key: string }) {
  return {
    owner: "fjbobo",
    repo: overrides.repo_key.split("/").pop() ?? "repo",
    project_ids: ["p1"],
    project_names: ["Alpha App"],
    code_lines: 0,
    languages: [],
    status: "ready" as const,
    ...overrides,
  };
}

const baseBlock: CodeScaleBlock = {
  total_code_lines: 0,
  repos: [],
};

describe("CodeScaleCard", () => {
  it("渲染卡头总量与仓库行（项目名、owner/repo、千分位行数）", () => {
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          total_code_lines: 1540,
          repos: [
            repo({ repo_key: "gh/fjbobo/web", code_lines: 1200 }),
            repo({
              repo_key: "gh/fjbobo/server",
              project_names: ["Beta Console"],
              code_lines: 340,
            }),
          ],
        }}
      />,
    );

    // 卡头总量是主数字（千分位），单位单独一段
    expect(screen.getByText("1,540")).toBeInTheDocument();
    expect(screen.getByText("行代码")).toBeInTheDocument();
    // 行数按 code_lines 降序（后端契约 + 前端同键重排）
    const rows = screen.getAllByTestId("code-scale-row");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("Alpha App");
    // 行级数字与合计同一记法：带「行」单位
    expect(within(rows[0]).getByText("1,200 行")).toBeInTheDocument();
    expect(within(rows[0]).getByText("fjbobo/web")).toBeInTheDocument();
    expect(rows[1]).toHaveTextContent("Beta Console");
    expect(within(rows[1]).getByText("340 行")).toBeInTheDocument();
  });

  it("共用仓库的多个项目合并成一行，项目名「、」连接", () => {
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [
            repo({
              repo_key: "gh/fjbobo/monorepo",
              project_names: ["Alpha App", "Beta Console"],
              code_lines: 100,
            }),
          ],
        }}
      />,
    );

    expect(screen.getByText("Alpha App、Beta Console")).toBeInTheDocument();
    expect(screen.getAllByTestId("code-scale-row")).toHaveLength(1);
  });

  it("超过 10 个代码库时折叠成一行不可点的「其他 N 个代码库」", () => {
    const repos = Array.from({ length: 11 }, (_, index) =>
      repo({
        repo_key: `gh/fjbobo/repo-${index}`,
        project_names: [`Project ${index}`],
        code_lines: 110 - index * 10,
      }),
    );
    render(<CodeScaleCard scale={{ ...baseBlock, repos }} />);

    expect(screen.getAllByTestId("code-scale-row")).toHaveLength(10);
    expect(screen.getByText("其他 1 个代码库")).toBeInTheDocument();
    // 折叠行没有真实入口，不可点
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
    expect(screen.queryByText("Project 10")).not.toBeInTheDocument();
  });

  it("语言占比条合并前 3 之外的语言为「其他」", () => {
    const languages: CodeLanguage[] = [
      { name: "TypeScript", code: 600, comment: 0, blank: 0, files: 6 },
      { name: "Go", code: 300, comment: 0, blank: 0, files: 3 },
      { name: "Rust", code: 50, comment: 0, blank: 0, files: 1 },
      { name: "Ruby", code: 50, comment: 0, blank: 0, files: 1 },
    ];
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [repo({ repo_key: "gh/fjbobo/mix", code_lines: 1000, languages })],
        }}
      />,
    );

    expect(screen.getByText("TypeScript 60%")).toBeInTheDocument();
    expect(screen.getByText("Go 30%")).toBeInTheDocument();
    expect(screen.getByText("Rust 5%")).toBeInTheDocument();
    // 前 3 之外的 Ruby 归入「其他」，不再单独出现
    expect(screen.getByText("其他 5%")).toBeInTheDocument();
    expect(screen.queryByText(/^Ruby/)).not.toBeInTheDocument();
    // 条段 = 前 3 + 其他，外加一层按行数比例定宽的容器
    const bar = screen.getByTestId("code-scale-langbar");
    expect(bar.querySelectorAll("div[style]")).toHaveLength(5);
  });

  it("占比条宽度按行数比例：最大仓满宽，小仓按比例缩", () => {
    const big = repo({
      repo_key: "gh/fjbobo/big",
      code_lines: 1000,
      languages: [{ name: "Go", code: 1000, comment: 0, blank: 0, files: 5 }],
    });
    const small = repo({
      repo_key: "gh/fjbobo/small",
      code_lines: 250,
      languages: [{ name: "Go", code: 250, comment: 0, blank: 0, files: 2 }],
    });
    render(<CodeScaleCard scale={{ ...baseBlock, repos: [big, small] }} />);

    // 行数差要看得见：最大仓 100%，250/1000 的仓 25%
    const bars = screen.getAllByTestId("code-scale-langbar");
    expect(bars).toHaveLength(2);
    const outerWidth = (el: HTMLElement) =>
      (el.querySelector("div[style]") as HTMLElement).style.width;
    expect(outerWidth(bars[0])).toBe("100%");
    expect(outerWidth(bars[1])).toBe("25%");
  });

  it("占比极小的语言显示 <1% 而不是 0%", () => {
    const languages: CodeLanguage[] = [
      { name: "Go", code: 999, comment: 0, blank: 0, files: 9 },
      { name: "Shell", code: 1, comment: 0, blank: 0, files: 1 },
    ];
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [repo({ repo_key: "gh/fjbobo/tiny", code_lines: 1000, languages })],
        }}
      />,
    );

    expect(screen.getByText("Go 100%")).toBeInTheDocument();
    expect(screen.getByText("Shell <1%")).toBeInTheDocument();
  });

  it("status≠ready 的行显示原因徽章，不出 0 数字", () => {
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [
            repo({
              repo_key: "gh/fjbobo/broken",
              status: "failed",
              error: "克隆失败：认证被拒绝",
            }),
          ],
        }}
      />,
    );

    // 徽章只说状态，不铺 git 原文（原文里常带克隆地址与端口）
    const badge = screen.getByText("采集失败");
    expect(badge).toHaveAttribute("title", "克隆失败：认证被拒绝");
    expect(badge.closest("[aria-label]")).toHaveAttribute(
      "aria-label",
      "采集失败：克隆失败：认证被拒绝",
    );
    expect(
      screen.queryByText("克隆失败：认证被拒绝"),
    ).not.toBeInTheDocument();
    // 失败行的 0 是占位，不能当真实读数展示
    expect(screen.queryByText("0")).not.toBeInTheDocument();
    // 没有可展开的语言明细
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });

  it("后端把状态短句填进 error 时不重复念（尚未采集：尚未采集）", () => {
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [
            repo({
              repo_key: "gh/fjbobo/pending",
              status: "pending",
              error: "尚未采集",
            }),
          ],
        }}
      />,
    );

    const badge = screen.getByText("尚未采集");
    expect(badge).toHaveAttribute("aria-label", "尚未采集");
  });

  it("error 缺失时按状态显示兜底文案", () => {
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [repo({ repo_key: "gh/fjbobo/huge", status: "too_large" })],
        }}
      />,
    );

    expect(screen.getByText("仓库过大")).toBeInTheDocument();
  });

  it("点开展开全部语言明细（code/comment/blank/files）", async () => {
    const user = userEvent.setup();
    const languages: CodeLanguage[] = [
      { name: "TypeScript", code: 600, comment: 40, blank: 30, files: 12 },
      { name: "CSS", code: 80, comment: 2, blank: 5, files: 3 },
    ];
    render(
      <CodeScaleCard
        scale={{
          ...baseBlock,
          repos: [repo({ repo_key: "gh/fjbobo/web", code_lines: 680, languages })],
        }}
      />,
    );

    const toggle = screen.getByRole("button", { name: "展开 2 种语言明细" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    await user.click(toggle);
    const close = screen.getByRole("button", { name: "收起语言明细" });
    expect(close).toHaveAttribute("aria-expanded", "true");
    expect(
      screen.getByText("代码 600 · 注释 40 · 空行 30 · 12 个文件"),
    ).toBeInTheDocument();
    expect(
      screen.getByText("代码 80 · 注释 2 · 空行 5 · 3 个文件"),
    ).toBeInTheDocument();

    await user.click(close);
    expect(
      screen.queryByText("代码 600 · 注释 40 · 空行 30 · 12 个文件"),
    ).not.toBeInTheDocument();
  });

  it("complete=false 显示暂不可用，卡头总量与行一并不渲染", () => {
    render(
      <CodeScaleCard
        scale={{
          complete: false,
          total_code_lines: 99999,
          repos: [repo({ repo_key: "gh/fjbobo/web", code_lines: 100 })],
        }}
      />,
    );

    expect(screen.getByText("暂不可用")).toBeInTheDocument();
    // 降级载荷里的数字是清零/旧值占位，卡头总量不渲染
    expect(screen.queryByText("99,999 行")).not.toBeInTheDocument();
    expect(screen.queryByTestId("code-scale-row")).not.toBeInTheDocument();
  });

  it("空态：没有已绑定代码仓的项目", () => {
    render(<CodeScaleCard scale={baseBlock} />);

    expect(screen.getByText("暂无已绑定代码仓的项目")).toBeInTheDocument();
    expect(screen.queryByTestId("code-scale-row")).not.toBeInTheDocument();
  });
});
