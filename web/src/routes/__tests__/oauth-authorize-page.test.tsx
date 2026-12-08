import { StrictMode } from "react";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import OAuthAuthorizePage from "@/routes/oauth/authorize";
import { withTestQueryClient } from "@/test/render";
import { signInAs, signOut, teardownAuth } from "@/test/auth";
import { useAuthStore } from "@/lib/store/auth-store";
import { ApiRequestError } from "@/lib/api/client";
import type { components } from "@/types/api.gen";

type OAuthAuthorizePreview = components["schemas"]["OAuthAuthorizePreview"];

const { preview, authorize, authLogout } = vi.hoisted(() => ({
  preview: vi.fn(),
  authorize: vi.fn(),
  authLogout: vi.fn(),
}));

vi.mock("@/lib/api/oauth", () => ({
  oauthApi: { preview, authorize },
}));

vi.mock("@/lib/api/auth", () => ({
  authApi: { logout: authLogout },
}));

const previewFixture: OAuthAuthorizePreview = {
  username: "verifybot",
  email: "verifybot@example.com",
  client_name: "Claude Code MCP",
  projects: [
    { id: "p-1", name: "Fast Ship" },
    { id: "p-2", name: "Mobile App" },
    { id: "p-3", name: "内部工具" },
  ],
  scopes: [],
  scope_locked: false,
};

const signedRequest = "signed-consent-context";
const fullQuery = `?request=${encodeURIComponent(signedRequest)}`;

// 同意页要同时断言 /oauth/consent 与登录回跳落点，这里自带双路由渲染。
function renderPage(entry: string) {
  return render(
    withTestQueryClient(
      <StrictMode>
        <MemoryRouter initialEntries={[entry]}>
          <Routes>
            <Route path="/oauth/consent" element={<OAuthAuthorizePage />} />
            <Route
              path="/login"
              element={<LoginProbe />}
            />
          </Routes>
        </MemoryRouter>
      </StrictMode>,
    ),
  );
}

// 登录回跳探针：把实际到达 /login 的 search 渲染出来供断言。
function LoginProbe() {
  const { search } = useLocation();
  return <div data-testid="login-page">{search}</div>;
}

beforeEach(() => {
  vi.clearAllMocks();
  signInAs("u1");
});

afterEach(() => {
  teardownAuth();
});

describe("OAuthAuthorizePage", () => {
  it("未登录跳登录页并携带完整 query 作为 next", () => {
    signOut();
    renderPage(`/oauth/consent${fullQuery}`);

    const expectedNext = encodeURIComponent(`/oauth/consent${fullQuery}`);
    expect(screen.getByTestId("login-page")).toHaveTextContent(
      `?next=${expectedNext}`,
    );
  });

  it("预览成功：显示当前账号、客户端名与项目清单", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    renderPage(`/oauth/consent${fullQuery}`);

    expect(await screen.findByText("「Claude Code MCP」")).toBeInTheDocument();
    expect(screen.getByText("verifybot")).toBeInTheDocument();
    expect(screen.getByText(/verifybot@example.com/)).toBeInTheDocument();
    // 品牌文案也叫 Fast Ship，项目用 checkbox 角色断言避免撞名。
    expect(
      screen.getByRole("checkbox", { name: "Fast Ship" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("checkbox", { name: "内部工具" }),
    ).toBeInTheDocument();
    expect(preview).toHaveBeenCalledWith({ request: signedRequest });
  });

  it("预览失败（客户端不存在/参数非法）：展示错误态", async () => {
    preview.mockRejectedValue(new Error("该应用不存在或授权参数非法"));
    renderPage(`/oauth/consent${fullQuery}`);

    expect(await screen.findByText("无法发起授权")).toBeInTheDocument();
    expect(screen.getByText(/该应用不存在或授权参数非法/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "同意授权" })).toBeNull();
    // 签名上下文仍有效时保留拒绝出口，避免流程只能等超时。
    const deny = screen.getByRole("link", { name: "取消授权并返回应用" });
    expect(deny).toHaveAttribute(
      "href",
      `/oauth/deny?request=${encodeURIComponent(signedRequest)}`,
    );
  });

  it("上下文已过期（40016）：不展示无效的拒绝出口", async () => {
    preview.mockRejectedValue(new ApiRequestError(400, 40016, "授权请求上下文无效或已过期"));
    renderPage(`/oauth/consent${fullQuery}`);

    expect(await screen.findByText("无法发起授权")).toBeInTheDocument();
    expect(
      screen.queryByRole("link", { name: "取消授权并返回应用" }),
    ).toBeNull();
  });

  it("缺少必要参数：提示授权链接无效，不发起预览", () => {
    renderPage("/oauth/consent");
    expect(screen.getByText("授权链接无效")).toBeInTheDocument();
    expect(preview).not.toHaveBeenCalled();
  });

  it("未选项目时禁止提交，选后提交成功跳转 redirect", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    authorize.mockResolvedValue({
      data: { redirect: "http://localhost:7777/callback?code=c1&state=st-1" },
    });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    const submit = await screen.findByRole("button", { name: "同意授权" });
    expect(submit).toBeDisabled();
    expect(screen.getByText("至少选择 1 个项目后才能授权")).toBeInTheDocument();

    await user.click(screen.getByRole("checkbox", { name: "Fast Ship" }));
    expect(submit).toBeEnabled();

    await user.click(submit);
    await waitFor(() =>
      expect(authorize).toHaveBeenCalledWith({
        request: signedRequest,
        project_ids: ["p-1"],
        write: false,
      }),
    );
    await waitFor(() =>
      expect(window.location.href).toBe(
        "http://localhost:7777/callback?code=c1&state=st-1",
      ),
    );
  });

  it("取消授权：以 access_denied 回调并保留 state", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    await screen.findByRole("button", { name: "同意授权" });
    await user.click(screen.getByRole("button", { name: "取消" }));

    await waitFor(() => {
      // 跳目标是同源 /oauth/deny（重定向目标由服务端校验后 302 附加 error）
      const deny = new URL(window.location.href);
      expect(deny.pathname).toBe("/oauth/deny");
      expect(deny.searchParams.get("request")).toBe(signedRequest);
    });
    expect(authorize).not.toHaveBeenCalled();
  });

  it("切换账号：吊销服务端会话、清本地凭证并带 next 进登录页", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    await screen.findByRole("button", { name: "同意授权" });
    await user.click(screen.getByRole("button", { name: "切换账号" }));

    // 服务端会话吊销被调用（与 UserNav 同语义）
    await waitFor(() => expect(authLogout).toHaveBeenCalled());
    // 本地凭证已清（触发未登录 <Navigate> 进登录页，next 保留完整授权参数）
    const expectedNext = encodeURIComponent(`/oauth/consent${fullQuery}`);
    expect(screen.getByTestId("login-page")).toHaveTextContent(
      `?next=${expectedNext}`,
    );
    expect(useAuthStore.getState().token).toBeNull();
  });

  it("显式 scope：锁定权限集，只能整组同意", async () => {
    preview.mockResolvedValue({
      data: {
        ...previewFixture,
        scopes: ["project:p-1:write", "project:p-3:read"],
        scope_locked: true,
      },
    });
    authorize.mockResolvedValue({ data: { redirect: "http://cb/?code=c" } });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    const submit = await screen.findByRole("button", { name: "同意授权" });
    // 权限集固定后不再有勾选、读写档与全选开关，提交按钮直接可用。
    expect(submit).toBeEnabled();
    expect(screen.queryByRole("checkbox")).toBeNull();
    expect(screen.queryByRole("radio")).toBeNull();
    expect(screen.queryByRole("button", { name: "全选" })).toBeNull();
    const lockedItem = screen.getByText(/^权限：读写/).closest("li");
    expect(lockedItem).not.toBeNull();
    expect(lockedItem).toHaveTextContent("Fast Ship");
    const readOnlyItem = screen.getByText("内部工具").closest("li");
    expect(readOnlyItem).not.toBeNull();
    expect(readOnlyItem).toHaveTextContent("权限：只读（查看项目与问题）");

    await user.click(submit);
    await waitFor(() =>
      expect(authorize).toHaveBeenCalledWith({
        request: signedRequest,
        project_ids: [],
        write: false,
      }),
    );
  });

  it("选读写档后提交带 write: true", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    authorize.mockResolvedValue({ data: { redirect: "http://cb/?code=c" } });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    await screen.findByRole("button", { name: "同意授权" });
    await user.click(screen.getByRole("checkbox", { name: "Mobile App" }));
    await user.click(screen.getByRole("radio", { name: /读写/ }));
    await user.click(screen.getByRole("button", { name: "同意授权" }));

    await waitFor(() =>
      expect(authorize).toHaveBeenCalledWith(
        expect.objectContaining({ write: true, project_ids: ["p-2"] }),
      ),
    );
  });

  it("全选后提交带全部 project_ids，按钮切为全不选", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    authorize.mockResolvedValue({ data: { redirect: "http://cb/?code=c" } });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    await screen.findByRole("button", { name: "同意授权" });
    await user.click(screen.getByRole("button", { name: "全选" }));

    expect(screen.getByRole("button", { name: "全不选" })).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: "Fast Ship" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "Mobile App" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "内部工具" })).toBeChecked();
    expect(screen.getByText("仅授权勾选的项目，可随时在设置中吊销")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "同意授权" }));
    await waitFor(() =>
      expect(authorize).toHaveBeenCalledWith({
        request: signedRequest,
        project_ids: ["p-1", "p-2", "p-3"],
        write: false,
      }),
    );
  });

  it("全不选后清空勾选并禁用提交，按钮回到全选", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    const submit = await screen.findByRole("button", { name: "同意授权" });
    await user.click(screen.getByRole("button", { name: "全选" }));
    await user.click(screen.getByRole("button", { name: "全不选" }));

    expect(screen.getByRole("button", { name: "全选" })).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: "Fast Ship" })).not.toBeChecked();
    expect(submit).toBeDisabled();
    expect(screen.getByText("至少选择 1 个项目后才能授权")).toBeInTheDocument();
  });

  it("逐个勾满后按钮也变为全不选", async () => {
    preview.mockResolvedValue({ data: previewFixture });
    const user = userEvent.setup();
    renderPage(`/oauth/consent${fullQuery}`);

    await screen.findByRole("button", { name: "同意授权" });
    for (const name of ["Fast Ship", "Mobile App", "内部工具"]) {
      await user.click(screen.getByRole("checkbox", { name }));
    }

    expect(screen.getByRole("button", { name: "全不选" })).toBeInTheDocument();

    // 取消任一项后按钮回到全选，二者始终与勾选集合一致。
    await user.click(screen.getByRole("checkbox", { name: "Mobile App" }));
    expect(screen.getByRole("button", { name: "全选" })).toBeInTheDocument();
  });

  it("没有任何项目时不渲染全选按钮", async () => {
    preview.mockResolvedValue({ data: { ...previewFixture, projects: [] } });
    renderPage(`/oauth/consent${fullQuery}`);

    expect(await screen.findByText(/你还没有任何项目/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "全选" })).toBeNull();
    expect(screen.getByRole("button", { name: "同意授权" })).toBeDisabled();
  });
});
