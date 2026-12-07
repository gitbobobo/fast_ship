import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HTTPError, type NormalizedOptions } from "ky";
import type { ReactElement } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { withTestQueryClient } from "@/test/render";
import {
  BatchCloseDialog,
  formatBatchCloseError,
} from "./batch-close-dialog";

const { batchCloseMock, onOpenChangeMock, toastSuccess } =
  vi.hoisted(() => ({
    batchCloseMock: vi.fn(),
    onOpenChangeMock: vi.fn(),
    toastSuccess: vi.fn(),
  }));

vi.mock("@/lib/api/issues", async (importOriginal) => {
  const original = await importOriginal<typeof import("@/lib/api/issues")>();
  return {
    ...original,
    issueApi: {
      ...original.issueApi,
      batchClose: (...args: unknown[]) => batchCloseMock(...args),
    },
  };
});

vi.mock("sonner", () => ({
  toast: {
    success: toastSuccess,
    error: vi.fn(),
    info: vi.fn(),
    warning: vi.fn(),
  },
}));

const ID_A = "11111111-1111-4111-8111-111111111111";
const ID_B = "22222222-2222-4222-8222-222222222222";
const ID_C = "33333333-3333-4333-8333-333333333333";

function makeEnvelope(data: unknown) {
  return { code: 0, message: "ok", data };
}

function dryRunItem(issueId: string, over: Record<string, unknown> = {}) {
  return {
    issue_id: issueId,
    project_id: "proj-1",
    project_name: "示例项目",
    reference: "INT-1",
    title: "第一个问题",
    source: "internal",
    workflow_status: "done",
    state_reason: "completed",
    status: "ready",
    ...over,
  };
}

function closeItem(issueId: string, status: string, over: Record<string, unknown> = {}) {
  return {
    issue_id: issueId,
    state_reason: "completed",
    status,
    ...over,
  };
}

/** dry_run / 提交统一走 issueApi.batchClose，按 dry_run 分流 */
function mockBatchClose(dryRunItems: unknown[], submitItems: unknown[]) {
  batchCloseMock.mockImplementation(async (payload: {
    items: { issue_id: string; state_reason: string }[];
    dry_run?: boolean;
  }) => {
    if (payload.dry_run) {
      return makeEnvelope({
        items: dryRunItems,
        total: dryRunItems.length,
        ready: dryRunItems.length,
        closed: 0,
        invalid: 0,
        failed: 0,
        elapsed_ms: 1,
      });
    }
    const closed = submitItems.filter(
      (item) => (item as { status: string }).status === "closed",
    ).length;
    return makeEnvelope({
      items: submitItems,
      total: submitItems.length,
      ready: 0,
      closed,
      invalid: submitItems.length - closed,
      failed: 0,
      elapsed_ms: 2,
    });
  });
}

async function pasteAndParse(user: ReturnType<typeof userEvent.setup>, text: string) {
  // fireEvent 直接置值：user.type 逐字符输入，长清单会拖到测试超时
  fireEvent.change(screen.getByRole("textbox"), { target: { value: text } });
  await user.click(screen.getByRole("button", { name: "解析" }));
}

function renderDialog() {
  render(
    withTestQueryClient(
      <BatchCloseDialog open onOpenChange={onOpenChangeMock} />,
    ) as ReactElement,
  );
}

describe("BatchCloseDialog 粘贴步", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("解析错误就地提示，不发请求也不进预览", async () => {
    const user = userEvent.setup();
    renderDialog();
    await pasteAndParse(user, "随便什么没有头行的文本");

    expect(screen.getByText(/不是可识别的关闭清单/)).toBeInTheDocument();
    expect(batchCloseMock).not.toHaveBeenCalled();
    expect(screen.queryByText("确认关闭问题")).not.toBeInTheDocument();
  });

  it("超过 200 条时跳过 dry_run、提示分批并禁用提交", async () => {
    const user = userEvent.setup();
    renderDialog();
    const lines = Array.from(
      { length: 201 },
      (_, i) =>
        `00000000-0000-4000-8000-${String(i).padStart(12, "0")} completed`,
    );
    await pasteAndParse(user, ["fast-ship-close v1", ...lines].join("\n"));

    expect(await screen.findByText(/超过 200 条，请分批粘贴/)).toBeInTheDocument();
    expect(batchCloseMock).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "关闭所选" })).toBeDisabled();
  });
});

describe("BatchCloseDialog 预览", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("解析不出与 invalid 的行置灰禁用勾选并写明原因，不阻塞其余行", async () => {
    const user = userEvent.setup();
    mockBatchClose(
      [
        dryRunItem(ID_A),
        dryRunItem(ID_B, {
          reference: "INT-2",
          title: "第二个问题",
          status: "invalid",
          error: "无权访问该项目",
        }),
      ],
      [],
    );
    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", "bad line", `${ID_A} completed`, `${ID_B} completed`].join(
        "\n",
      ),
    );

    expect(await screen.findByText("第一个问题")).toBeInTheDocument();
    // 解析不出的行：展示本地行号 + 原文 + 原因
    expect(screen.getByText(/第 2 行：无法解析/)).toBeInTheDocument();
    // 后端 invalid 行：置灰禁用勾选、写明原因（Base UI 用 data-disabled 标记）
    expect(screen.getByText("无权访问该项目")).toBeInTheDocument();
    const invalidCheckbox = screen.getByRole("checkbox", { name: "关闭 INT-2" });
    expect(invalidCheckbox).toHaveAttribute("data-disabled");
    expect(invalidCheckbox).not.toBeChecked();
    // 无效行不阻塞其余行：ready 行正常勾选，计数不含无效行
    expect(screen.getByRole("checkbox", { name: "关闭 INT-1" })).toBeEnabled();
    expect(screen.getByText("将关闭 1 条")).toBeInTheDocument();
  });

  it("invalid 行显示后端原因且不重复提交，ready 行可切换原因后提交", async () => {
    const user = userEvent.setup();
    mockBatchClose(
      [
        dryRunItem(ID_A),
        dryRunItem(ID_C, { reference: "INT-3", title: "第三个问题" }),
      ],
      [],
    );
    renderDialog();
    await pasteAndParse(
      user,
      [
        "fast-ship-close v1",
        `${ID_A} completed`,
        `${ID_C} completed`,
      ].join("\n"),
    );

    expect(await screen.findByText("第一个问题")).toBeInTheDocument();

    // 原因切换：第一行改为 not_planned
    await user.click(screen.getByRole("combobox", { name: "关闭原因 INT-1" }));
    await user.click(await screen.findByRole("option", { name: "不计划做" }));

    mockBatchClose(
      [
        dryRunItem(ID_A),
        dryRunItem(ID_C, { reference: "INT-3", title: "第三个问题" }),
      ],
      [],
    );
    await user.click(screen.getByRole("button", { name: "关闭所选" }));
    await waitFor(() => expect(batchCloseMock).toHaveBeenCalledTimes(2));
    expect(batchCloseMock.mock.calls[1][0]).toMatchObject({
      items: [
        { issue_id: ID_A, state_reason: "not_planned" },
        { issue_id: ID_C, state_reason: "completed" },
      ],
    });
    expect((batchCloseMock.mock.calls[1][0] as { dry_run?: boolean }).dry_run).toBeFalsy();
  });

  it("workflow_status 不是 done 的行显示未完成标记", async () => {
    const user = userEvent.setup();
    mockBatchClose(
      [
        dryRunItem(ID_A, { workflow_status: "todo" }),
        dryRunItem(ID_B, { reference: "INT-2", title: "第二个问题" }),
      ],
      [],
    );
    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", `${ID_A} completed`, `${ID_B} completed`].join("\n"),
    );

    expect(await screen.findByText("第一个问题")).toBeInTheDocument();
    expect(screen.getByText("未完成")).toBeInTheDocument();
    // done 行无标记：仅一个标记
    expect(screen.getAllByText("未完成")).toHaveLength(1);
    // 未完成行仍可正常勾选
    expect(screen.getByRole("checkbox", { name: "关闭 INT-1" })).toBeEnabled();
  });

  it("全部成功时自动关闭弹窗并 toast", async () => {
    const user = userEvent.setup();
    mockBatchClose(
      [dryRunItem(ID_A), dryRunItem(ID_B, { reference: "INT-2", title: "第二个问题" })],
      [closeItem(ID_A, "closed"), closeItem(ID_B, "closed")],
    );
    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", `${ID_A} completed`, `${ID_B} completed`].join("\n"),
    );

    await user.click(await screen.findByRole("button", { name: "关闭所选" }));
    await waitFor(() => {
      expect(onOpenChangeMock).toHaveBeenCalledWith(false);
      expect(toastSuccess).toHaveBeenCalledWith("已关闭 2 个问题");
    });
  });

  it("部分失败时弹窗不关：失败行保留勾选与原因，可直接重试", async () => {
    const user = userEvent.setup();
    // 第一次提交：A 成功、B 限流失败
    batchCloseMock.mockImplementation(async (payload: {
      items: { issue_id: string; state_reason: string }[];
      dry_run?: boolean;
    }) => {
      if (payload.dry_run) {
        return makeEnvelope({
          items: [dryRunItem(ID_A), dryRunItem(ID_B, { reference: "INT-2", title: "第二个问题" })],
          total: 2,
          ready: 2,
          closed: 0,
          invalid: 0,
          failed: 0,
          elapsed_ms: 1,
        });
      }
      // 第二次提交只剩 B，成功收尾
      if (payload.items.length === 1) {
        return makeEnvelope({
          items: [closeItem(ID_B, "closed", { reference: "INT-2" })],
          total: 1,
          ready: 0,
          closed: 1,
          invalid: 0,
          failed: 0,
          elapsed_ms: 2,
        });
      }
      return makeEnvelope({
        items: [
          closeItem(ID_A, "closed"),
          closeItem(ID_B, "failed", {
            reference: "INT-2",
            error: "GitHub 请求被限流，本次未关闭，可重试",
          }),
        ],
        total: 2,
        ready: 0,
        closed: 1,
        invalid: 0,
        failed: 1,
        elapsed_ms: 2,
      });
    });

    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", `${ID_A} completed`, `${ID_B} completed`].join("\n"),
    );
    await user.click(await screen.findByRole("button", { name: "关闭所选" }));

    // 弹窗不关；A 标已关闭并禁用勾选；B 显示原因且保持勾选
    expect(onOpenChangeMock).not.toHaveBeenCalledWith(false);
    expect(await screen.findByText("已关闭")).toBeInTheDocument();
    const failedCheckbox = screen.getByRole("checkbox", { name: "关闭 INT-2" });
    expect(failedCheckbox).toBeEnabled();
    expect(failedCheckbox).toBeChecked();
    expect(screen.getByText("GitHub 请求被限流，本次未关闭，可重试")).toBeInTheDocument();

    // 直接再次提交：payload 只剩失败行
    await user.click(screen.getByRole("button", { name: "关闭所选" }));
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("已关闭 1 个问题"));
    expect(onOpenChangeMock).toHaveBeenCalledWith(false);
    const submits = batchCloseMock.mock.calls.filter(
      (call) => !(call[0] as { dry_run?: boolean }).dry_run,
    );
    expect(submits[1][0].items).toEqual([{ issue_id: ID_B, state_reason: "completed" }]);
  });

  it("请求层超时不把行标失败：顶部提示刷新确认，保留勾选", async () => {
    const user = userEvent.setup();
    batchCloseMock.mockImplementation(async (payload: { dry_run?: boolean }) => {
      if (payload.dry_run) {
        return makeEnvelope({
          items: [dryRunItem(ID_A)],
          total: 1,
          ready: 1,
          closed: 0,
          invalid: 0,
          failed: 0,
          elapsed_ms: 1,
        });
      }
      const err = new Error("Request timed out");
      err.name = "TimeoutError";
      throw err;
    });

    renderDialog();
    await pasteAndParse(user, ["fast-ship-close v1", `${ID_A} completed`].join("\n"));
    await user.click(await screen.findByRole("button", { name: "关闭所选" }));

    expect(await screen.findByText(/部分问题可能已关闭/)).toBeInTheDocument();
    expect(screen.queryByText("已关闭")).not.toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: "关闭 INT-1" })).toBeChecked();
  });
});

describe("formatBatchCloseError", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("maps TimeoutError to a refresh hint", async () => {
    const err = new Error("Request timed out");
    err.name = "TimeoutError";
    await expect(formatBatchCloseError(err)).resolves.toBe(
      "请求超时：部分问题可能已关闭，请刷新确认结果",
    );
  });

  it("keeps HTTPError body message", async () => {
    const response = new Response(
      JSON.stringify({ message: "项目尚未关联 GitHub 仓库" }),
      { status: 400, headers: { "content-type": "application/json" } },
    );
    const request = new Request("https://fast-ship.test/api/issues/batch-close", {
      method: "POST",
    });
    const options = { method: "POST" } as NormalizedOptions;
    await expect(
      formatBatchCloseError(new HTTPError(response, request, options)),
    ).resolves.toBe("项目尚未关联 GitHub 仓库");
  });

  it("falls back to generic copy for other errors", async () => {
    await expect(formatBatchCloseError(new Error("boom"))).resolves.toBe(
      "批量关闭失败",
    );
  });

  it("maps network failures and gateway timeouts to the refresh hint", async () => {
    await expect(formatBatchCloseError(new TypeError("fetch failed"))).resolves.toBe(
      "请求超时：部分问题可能已关闭，请刷新确认结果",
    );
    const request = new Request("https://fast-ship.test/api/issues/batch-close", {
      method: "POST",
    });
    const options = { method: "POST" } as NormalizedOptions;
    for (const status of [502, 503, 504]) {
      const html = new Response("<html>gateway oops</html>", { status });
      await expect(
        formatBatchCloseError(new HTTPError(html, request, options)),
      ).resolves.toBe("请求超时：部分问题可能已关闭，请刷新确认结果");
    }
  });

  it("maps 5xx with JSON body to the refresh hint, keeps 4xx message", async () => {
    const request = new Request("https://fast-ship.test/api/issues/batch-close", {
      method: "POST",
    });
    const options = { method: "POST" } as NormalizedOptions;
    const body = new Response(JSON.stringify({ message: "服务器内部错误" }), {
      status: 500,
      headers: { "Content-Type": "application/json" },
    });
    await expect(
      formatBatchCloseError(new HTTPError(body, request, options)),
    ).resolves.toBe(
      "请求超时：部分问题可能已关闭，请刷新确认结果（服务器内部错误）",
    );
    const clientErr = new Response(JSON.stringify({ message: "参数错误" }), {
      status: 400,
      headers: { "Content-Type": "application/json" },
    });
    await expect(
      formatBatchCloseError(new HTTPError(clientErr, request, options)),
    ).resolves.toBe("参数错误");
  });
});

describe("BatchCloseDialog 审查轮修复（INT-246）", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("超过 200 条时提交禁用，但取消勾选降到 200 条以内即可提交", async () => {
    const user = userEvent.setup();
    const ids = Array.from(
      { length: 201 },
      (_, i) => `00000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
    );
    batchCloseMock.mockImplementation(async (payload: { items: unknown[]; dry_run?: boolean }) =>
      makeEnvelope({
        items: payload.items.map((item) => closeItem((item as { issue_id: string }).issue_id, "closed")),
        total: payload.items.length,
        ready: payload.items.length,
        closed: payload.items.length,
        invalid: 0,
        failed: 0,
        elapsed_ms: 1,
      }),
    );
    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", ...ids.map((id) => `${id} completed`)].join("\n"),
    );

    expect(screen.getByText(/超过 200 条/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "关闭所选" })).toBeDisabled();

    await user.click(screen.getAllByRole("checkbox")[0]);
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "关闭所选" })).toBeEnabled();
    });
    expect(screen.getByText("将关闭 200 条")).toBeInTheDocument();
  });

  it("提交结果全部 invalid 时不当作成功：弹窗保留并逐条显示原因", async () => {
    const user = userEvent.setup();
    mockBatchClose(
      [dryRunItem(ID_A), dryRunItem(ID_B, { reference: "INT-2", title: "第二个问题" })],
      [
        closeItem(ID_A, "invalid", { error: "该问题当前不是 open 状态" }),
        closeItem(ID_B, "invalid", { error: "该问题当前不是 open 状态" }),
      ],
    );
    renderDialog();
    await pasteAndParse(
      user,
      ["fast-ship-close v1", `${ID_A} completed`, `${ID_B} completed`].join("\n"),
    );

    await user.click(await screen.findByRole("button", { name: "关闭所选" }));
    await waitFor(() => {
      expect(screen.getAllByText("该问题当前不是 open 状态")).toHaveLength(2);
    });
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(onOpenChangeMock).not.toHaveBeenCalledWith(false);
  });

  it("看板直达模式下 dry_run 失败后「重试」真的重发请求", async () => {
    const user = userEvent.setup();
    let dryRunAttempts = 0;
    batchCloseMock.mockImplementation(async (payload: { dry_run?: boolean }) => {
      if (!payload.dry_run) {
        return makeEnvelope({
          items: [closeItem(ID_A, "closed")],
          total: 1,
          ready: 0,
          closed: 1,
          invalid: 0,
          failed: 0,
          elapsed_ms: 1,
        });
      }
      dryRunAttempts += 1;
      if (dryRunAttempts === 1) throw new TypeError("Failed to fetch");
      return makeEnvelope({
        items: [dryRunItem(ID_A)],
        total: 1,
        ready: 1,
        closed: 0,
        invalid: 0,
        failed: 0,
        elapsed_ms: 1,
      });
    });

    render(
      withTestQueryClient(
        <BatchCloseDialog
          open
          onOpenChange={onOpenChangeMock}
          initialItems={[{ issueId: ID_A, stateReason: "completed" }]}
        />,
      ) as ReactElement,
    );

    expect(await screen.findByText("预览加载失败，请重试")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "重试" }));
    expect(await screen.findByText("第一个问题")).toBeInTheDocument();
    expect(dryRunAttempts).toBe(2);
  });

  it("名单本身取失败时显示错误与「重试」，重试交给调用方重取名单", async () => {
    const user = userEvent.setup();
    const refetch = vi.fn();
    render(
      withTestQueryClient(
        <BatchCloseDialog
          open
          onOpenChange={onOpenChangeMock}
          initialError="获取「已完成」问题失败，请重试"
          onRetryInitial={refetch}
        />,
      ) as ReactElement,
    );

    expect(await screen.findByText("获取「已完成」问题失败，请重试")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "重试" }));
    expect(refetch).toHaveBeenCalledTimes(1);
  });
});
