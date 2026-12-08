import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import OAuthAppsPage from "@/routes/settings/oauth-apps";
import type { components } from "@/types/api.gen";
import {
  useOAuthAuthorizations,
  useRevokeOAuthAuthorization,
} from "@/lib/hooks/use-oauth";
import { useProjects } from "@/lib/hooks/use-projects";
import { useDeploymentSettings } from "@/lib/hooks/use-deployment";
import { copyWithToast } from "@/lib/copy";
import { renderWithRoute } from "@/test/render";
import { formatDate } from "@/lib/utils/format";

type OAuthAuthorization = components["schemas"]["OAuthAuthorization"];
type Project = components["schemas"]["Project"];

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}));

vi.mock("@/lib/hooks/use-oauth", () => ({
  useOAuthAuthorizations: vi.fn(),
  useRevokeOAuthAuthorization: vi.fn(),
}));

vi.mock("@/lib/hooks/use-projects", () => ({
  useProjects: vi.fn(),
}));

vi.mock("@/lib/hooks/use-deployment", () => ({
  useDeploymentSettings: vi.fn(),
}));

vi.mock("@/lib/copy", () => ({ copyWithToast: vi.fn() }));

vi.mock("@/lib/hooks/use-notifications", () => ({
  NOTIFICATION_UNREAD_POLL_MS: 30000,
  useNotifications: vi.fn(() => ({ data: [] })),
  useUnreadNotificationCount: vi.fn(() => ({ data: 0 })),
  useMarkNotificationRead: vi.fn(() => ({ mutate: vi.fn(), mutateAsync: vi.fn() })),
  useMarkAllNotificationsRead: vi.fn(() => ({ mutate: vi.fn(), mutateAsync: vi.fn() })),
}));

const projectsFixture: Project[] = [
  { id: "p-1", name: "Fast Ship" },
  { id: "p-2", name: "Mobile App" },
  { id: "p-gone", name: "已删除项目" },
] as Project[];

const authFixture: OAuthAuthorization = {
  id: "oa-1",
  client_name: "Claude Code MCP",
  scopes: "project:p-1:read project:p-2:write",
  created_at: "2026-10-01T00:00:00Z",
};

const revokeMutateAsync = vi.fn();

function renderPage() {
  return renderWithRoute(<OAuthAppsPage />, {
    path: "/settings/oauth-apps",
    initialEntry: "/settings/oauth-apps",
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(useOAuthAuthorizations).mockReturnValue({
    data: [authFixture],
    isLoading: false,
  } as unknown as ReturnType<typeof useOAuthAuthorizations>);
  vi.mocked(useProjects).mockReturnValue({
    data: { items: projectsFixture, total: 3, page: 1, page_size: 20 },
    isLoading: false,
  } as unknown as ReturnType<typeof useProjects>);
  vi.mocked(useRevokeOAuthAuthorization).mockReturnValue({
    mutateAsync: revokeMutateAsync,
    isPending: false,
  } as unknown as ReturnType<typeof useRevokeOAuthAuthorization>);
  vi.mocked(useDeploymentSettings).mockReturnValue({
    data: {
      public_url: "https://fs.example.com",
      public_url_source: "database",
      updated_at: null,
    },
    isLoading: false,
  } as unknown as ReturnType<typeof useDeploymentSettings>);
});

describe("OAuthAppsPage", () => {
  it("列表渲染客户端名、读写档、项目名与授权时间", () => {
    renderPage();

    const row = screen.getByRole("row", { name: /Claude Code MCP/ });
    expect(row).toHaveTextContent("权限 · 读写");
    // 同名应用可能有多条授权，行内用项目总数区分。
    expect(row).toHaveTextContent("2 个项目");
    // scope 串里的项目 id 映射成项目名，按标签逐个展示。
    expect(within(row).getByText("Fast Ship")).toBeInTheDocument();
    expect(within(row).getByText("Mobile App")).toBeInTheDocument();
    expect(row).toHaveTextContent(formatDate(authFixture.created_at));
  });

  it("项目多时折叠为「+N」，可展开并收起", async () => {
    const manyProjects = Array.from({ length: 8 }, (_, i) => ({
      id: `bulk-${i + 1}`,
      name: `项目 ${i + 1}`,
    })) as Project[];
    vi.mocked(useProjects).mockReturnValue({
      data: { items: manyProjects, total: manyProjects.length, page: 1, page_size: 20 },
      isLoading: false,
    } as unknown as ReturnType<typeof useProjects>);
    vi.mocked(useOAuthAuthorizations).mockReturnValue({
      data: [
        {
          ...authFixture,
          scopes: manyProjects.map((p) => `project:${p.id}:read`).join(" "),
        },
      ],
      isLoading: false,
    } as unknown as ReturnType<typeof useOAuthAuthorizations>);
    const user = userEvent.setup();
    renderPage();

    const row = screen.getByRole("row", { name: /Claude Code MCP/ });
    // 行内折叠开关的 aria-expanded 不应把整行涂成悬停/选中色；
    // 断言完整类名 token，前缀匹配会把丢了 :not(:hover) 条件的回归放过去。
    expect(row.className.split(/\s+/)).toContain(
      "[&:not(:hover)]:has-aria-expanded:bg-transparent",
    );
    // 默认只平铺 6 个，其余折叠为「+2」。
    expect(within(row).getByText("项目 6")).toBeInTheDocument();
    expect(within(row).queryByText("项目 7")).toBeNull();

    const toggle = within(row).getByRole("button", { name: "+2 展开" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");

    // 键盘展开：开关复用同一节点，焦点与 aria-expanded 一并跟上。
    toggle.focus();
    await user.keyboard("{Enter}");
    const expandedToggle = within(row).getByRole("button", { name: "收起" });
    expect(expandedToggle).toBe(toggle);
    expect(expandedToggle).toHaveAttribute("aria-expanded", "true");
    expect(expandedToggle).toHaveFocus();
    expect(within(row).getByText("项目 8")).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /展开/ })).toBeNull();

    await user.click(expandedToggle);
    expect(within(row).queryByText("项目 8")).toBeNull();
    expect(within(row).getByText("项目 6")).toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "+2 展开" })).toHaveFocus();
  });

  it("scope 全为 read 时展示只读档", () => {
    vi.mocked(useOAuthAuthorizations).mockReturnValue({
      data: [{ ...authFixture, scopes: "project:p-1:read" }],
      isLoading: false,
    } as unknown as ReturnType<typeof useOAuthAuthorizations>);
    renderPage();

    expect(screen.getByText("权限 · 只读")).toBeInTheDocument();
    expect(screen.queryByText("权限 · 读写")).toBeNull();
  });

  it("项目 id 对不上名字时退回截断 id 展示", () => {
    vi.mocked(useOAuthAuthorizations).mockReturnValue({
      data: [{ ...authFixture, scopes: "project:unknown-id:read" }],
      isLoading: false,
    } as unknown as ReturnType<typeof useOAuthAuthorizations>);
    renderPage();

    expect(screen.getByText(/项目 unknown-…/)).toBeInTheDocument();
  });

  it("空列表显示空态", () => {
    vi.mocked(useOAuthAuthorizations).mockReturnValue({
      data: [],
      isLoading: false,
    } as unknown as ReturnType<typeof useOAuthAuthorizations>);
    renderPage();

    expect(screen.getByText("还没有已授权的应用")).toBeInTheDocument();
  });

  it("吊销：确认后调用 DELETE 并刷新列表", async () => {
    revokeMutateAsync.mockResolvedValue(null);
    const user = userEvent.setup();
    renderPage();

    await user.click(screen.getByRole("button", { name: "吊销 Claude Code MCP 的授权" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("吊销 Claude Code MCP 的授权？");

    await user.click(within(dialog).getByRole("button", { name: "确认吊销" }));
    await waitFor(() => expect(revokeMutateAsync).toHaveBeenCalledWith("oa-1"));
  });

  it("MCP 服务地址：由 public_url 拼出 /mcp 并可复制", async () => {
    const user = userEvent.setup();
    renderPage();

    expect(screen.getByText("https://fs.example.com/mcp")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "复制 MCP 服务地址" }));
    expect(copyWithToast).toHaveBeenCalledWith(
      "https://fs.example.com/mcp",
      "已复制 MCP 服务地址",
    );
  });

  it("MCP 服务地址：未配置 public_url 时提示去部署设置填写", () => {
    vi.mocked(useDeploymentSettings).mockReturnValue({
      data: {
        public_url: "",
        public_url_source: "none",
        updated_at: null,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useDeploymentSettings>);
    renderPage();

    expect(screen.getByText(/尚未配置对外访问地址/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "复制 MCP 服务地址" })).toBeNull();
  });

  it("吊销失败：提示错误且不假报成功", async () => {
    revokeMutateAsync.mockRejectedValue(new Error("boom"));
    const user = userEvent.setup();
    renderPage();

    await user.click(screen.getByRole("button", { name: "吊销 Claude Code MCP 的授权" }));
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "确认吊销" }));

    await waitFor(() => expect(revokeMutateAsync).toHaveBeenCalled());
    // 失败路径走 toast.error，不出现成功 toast（sonner 已被 mock）。
    const { toast } = await import("sonner");
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("吊销失败，请重试"));
  });
});
