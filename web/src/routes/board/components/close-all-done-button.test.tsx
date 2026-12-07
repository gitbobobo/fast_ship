import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { withTestQueryClient } from "@/test/render";
import { CloseAllDoneButton } from "./close-all-done-button";

const { listMock, batchCloseMock } = vi.hoisted(() => ({
  listMock: vi.fn(),
  batchCloseMock: vi.fn(),
}));

vi.mock("@/lib/api/issues", async (importOriginal) => {
  const original = await importOriginal<typeof import("@/lib/api/issues")>();
  return {
    ...original,
    issueApi: {
      ...original.issueApi,
      list: (...args: unknown[]) => listMock(...args),
      batchClose: (...args: unknown[]) => batchCloseMock(...args),
    },
  };
});

function makeEnvelope(data: unknown) {
  return { code: 0, message: "ok", data };
}

function makeIssue(index: number) {
  const id = `00000000-0000-4000-8000-${String(index).padStart(12, "0")}`;
  return {
    id,
    project_id: "proj-1",
    source: "internal",
    sequence_number: index + 1,
    reference: `INT-${index + 1}`,
    state: "open",
    state_reason: "",
    title: `问题 ${index + 1}`,
    body: "",
    body_html: "",
    author: { login: "alice", avatar_url: "" },
    unread_comments_count: 0,
    closed_at: null,
    created_at: "2026-08-22T00:00:00Z",
    updated_at: "2026-08-22T00:00:00Z",
    internal_meta: {
      workflow_status: "done",
      progress_percent: null,
      checklist_total: 0,
      checklist_done: 0,
      labels: [],
    },
  };
}

/** open+done 列表分页：total 201 时第三页取到第 201 条即截断 */
function mockListTotal(total: number) {
  listMock.mockImplementation(async (_projectId: string, params: { page?: number; page_size?: number }) => {
    const page = params.page ?? 1;
    const pageSize = params.page_size ?? 100;
    const start = (page - 1) * pageSize;
    const count = Math.max(0, Math.min(pageSize, total - start));
    return makeEnvelope({
      items: Array.from({ length: count }, (_, i) => makeIssue(start + i)),
      total,
      page,
      page_size: pageSize,
    });
  });
}

function mockDryRun(items: unknown[]) {
  batchCloseMock.mockImplementation(async () =>
    makeEnvelope({
      items,
      total: items.length,
      ready: items.length,
      closed: 0,
      invalid: 0,
      failed: 0,
      elapsed_ms: 1,
    }),
  );
}

describe("CloseAllDoneButton（看板入口）", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("点「关闭全部」翻页取 open+done ID 后直接进预览，走 dry_run", async () => {
    const user = userEvent.setup();
    mockListTotal(2);
    mockDryRun([
      {
        issue_id: makeIssue(0).id,
        project_id: "proj-1",
        project_name: "示例项目",
        reference: "INT-1",
        title: "问题 1",
        source: "internal",
        workflow_status: "done",
        state_reason: "completed",
        status: "ready",
      },
      {
        issue_id: makeIssue(1).id,
        project_id: "proj-1",
        project_name: "示例项目",
        reference: "INT-2",
        title: "问题 2",
        source: "internal",
        workflow_status: "done",
        state_reason: "completed",
        status: "ready",
      },
    ]);

    render(withTestQueryClient(<CloseAllDoneButton projectId="proj-1" />));
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));

    // 预览出现（先加载态再填充）
    expect(await screen.findByText("问题 1")).toBeInTheDocument();
    expect(screen.getByText("问题 2")).toBeInTheDocument();

    // 翻页取 ID：state=open + workflow_status=done + page_size=100
    await waitFor(() => expect(listMock).toHaveBeenCalled());
    expect(listMock.mock.calls[0][1]).toMatchObject({
      state: "open",
      workflow_status: "done",
      page_size: 100,
    });

    // dry_run 载荷：全部 completed、默认勾选两条
    await waitFor(() => expect(batchCloseMock).toHaveBeenCalled());
    expect(batchCloseMock.mock.calls[0][0]).toEqual({
      dry_run: true,
      items: [
        { issue_id: makeIssue(0).id, state_reason: "completed" },
        { issue_id: makeIssue(1).id, state_reason: "completed" },
      ],
    });
    expect(screen.getByText("将关闭 2 条")).toBeInTheDocument();
  });

  it("重开弹窗时以最新名单为准，不用上一次的缓存名单", async () => {
    const user = userEvent.setup();
    const ready = (index: number) => ({
      issue_id: makeIssue(index).id,
      project_id: "proj-1",
      project_name: "示例项目",
      reference: `INT-${index + 1}`,
      title: `问题 ${index + 1}`,
      source: "internal",
      workflow_status: "done",
      state_reason: "completed",
      status: "ready",
    });
    mockListTotal(2);
    mockDryRun([ready(0), ready(1)]);

    render(withTestQueryClient(<CloseAllDoneButton projectId="proj-1" />));
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));
    expect(await screen.findByText("将关闭 2 条")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "取消" }));

    // 期间「问题 2」被拖出「已完成」：名单只剩一条，重开必须以新名单为准。
    mockListTotal(1);
    mockDryRun([ready(0)]);
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));

    await waitFor(() => expect(screen.getByText("将关闭 1 条")).toBeInTheDocument());
    expect(screen.queryByText("问题 2")).not.toBeInTheDocument();
    expect(batchCloseMock.mock.calls.at(-1)?.[0]).toEqual({
      dry_run: true,
      items: [{ issue_id: makeIssue(0).id, state_reason: "completed" }],
    });
  });

  it("重开时名单请求失败：走错误态，不拿上一次的名单进预览", async () => {
    const user = userEvent.setup();
    const ready = (index: number) => ({
      issue_id: makeIssue(index).id,
      project_id: "proj-1",
      project_name: "示例项目",
      reference: `INT-${index + 1}`,
      title: `问题 ${index + 1}`,
      source: "internal",
      workflow_status: "done",
      state_reason: "completed",
      status: "ready",
    });
    mockListTotal(2);
    mockDryRun([ready(0), ready(1)]);

    render(withTestQueryClient(<CloseAllDoneButton projectId="proj-1" />));
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));
    expect(await screen.findByText("将关闭 2 条")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "取消" }));

    // 期间「问题 2」已被拖出「已完成」，而这次取名单失败：绝不能拿上一次的
    // 两条名单进预览（否则会把已恢复工作的问题一起关掉）。
    batchCloseMock.mockClear();
    listMock.mockImplementation(async () => {
      throw new Error("network down");
    });
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));

    expect(
      await screen.findByText("获取「已完成」问题失败，请重试"),
    ).toBeInTheDocument();
    expect(screen.queryByText("将关闭 2 条")).not.toBeInTheDocument();
    expect(screen.queryByText("问题 1")).not.toBeInTheDocument();
    expect(batchCloseMock).not.toHaveBeenCalled();

    // 「重试」真的重发名单请求，成功后进预览
    mockListTotal(1);
    mockDryRun([ready(0)]);
    const callsBefore = listMock.mock.calls.length;
    await user.click(screen.getByRole("button", { name: "重试" }));
    await waitFor(() =>
      expect(listMock.mock.calls.length).toBeGreaterThan(callsBefore),
    );
    expect(await screen.findByText("将关闭 1 条")).toBeInTheDocument();
  });

  it("超过 200 条时直接提示超限并禁用提交，不发 dry_run", async () => {
    const user = userEvent.setup();
    mockListTotal(201);

    render(withTestQueryClient(<CloseAllDoneButton projectId="proj-1" />));
    await user.click(screen.getByRole("button", { name: /关闭全部/ }));

    expect(await screen.findByText(/超过 200 条，请分批粘贴/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "关闭所选" })).toBeDisabled();
    expect(batchCloseMock).not.toHaveBeenCalled();
    // 取到 201 条即停止翻页，用于超限判定
    await waitFor(() => expect(listMock).toHaveBeenCalledTimes(3));
  });
});
