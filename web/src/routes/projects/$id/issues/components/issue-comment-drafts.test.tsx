import { screen, waitFor } from "@testing-library/react";
import { QueryClient } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { IssueCommentDrafts } from "./issue-comment-drafts";
import type { IssueCommentDraft } from "@/lib/api/issues";
import { renderWithRoute } from "@/test/render";
import { toast } from "sonner";

vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
  },
}));

const publishMutateAsync = vi.fn();
const rejectMutateAsync = vi.fn();
const archiveMutateAsync = vi.fn();
let drafts: IssueCommentDraft[] = [];

vi.mock("@/lib/hooks/use-issue-comment-drafts", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("@/lib/hooks/use-issue-comment-drafts")>();
  return {
    ...actual,
    useIssueCommentDrafts: () => ({ data: drafts, isLoading: false }),
    usePublishCommentDraft: () => ({ mutateAsync: publishMutateAsync, isPending: false, variables: undefined }),
    useRejectCommentDraft: () => ({ mutateAsync: rejectMutateAsync, isPending: false, variables: undefined }),
    useArchiveCommentDraft: () => ({ mutateAsync: archiveMutateAsync, isPending: false, variables: undefined }),
  };
});

function makeDraft(overrides: Partial<IssueCommentDraft> = {}): IssueCommentDraft {
  return {
    id: "draft-1",
    issue_id: "issue-1",
    project_id: "project-1",
    status: "pending",
    body: "**待确认内容**\n<!-- hidden -->",
    repo_owner: "owner",
    repo_name: "repo",
    issue_number: 42,
    issue_url: "https://github.com/owner/repo/issues/42",
    actor_login: "fastship-bot",
    created_at: new Date(Date.now() - 60_000).toISOString(),
    expires_at: new Date(Date.now() + 3600_000).toISOString(),
    remaining_seconds: 3600,
    expired: false,
    handled_at: null,
    remote_comment_url: "",
    error_category: "",
    mirror_pending: false,
    ...overrides,
  };
}

describe("IssueCommentDrafts", () => {
  beforeEach(() => {
    publishMutateAsync.mockReset().mockResolvedValue({ data: makeDraft({ status: "published" }) });
    rejectMutateAsync.mockReset().mockResolvedValue({ data: makeDraft({ status: "rejected" }) });
    archiveMutateAsync.mockReset().mockResolvedValue({ data: makeDraft({ status: "archived" }) });
    drafts = [];
    vi.mocked(toast.success).mockClear();
    vi.mocked(toast.error).mockClear();
  });

  it("renders nothing when there are no drafts", () => {
    const { container } = renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);
    expect(container).toBeEmptyDOMElement();
  });

  it("shows target, actor and body only after expanding", async () => {
    drafts = [makeDraft()];
    const { container } = renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(container.firstChild).toHaveClass("mb-6");
    expect(screen.getByText("待确认的 GitHub 评论")).toBeInTheDocument();
    expect(screen.getByText("owner/repo#42")).toBeInTheDocument();
    expect(screen.getByText(/以 @fastship-bot 身份发布/)).toBeInTheDocument();
    expect(screen.queryByText(/hidden/)).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "查看完整原文" }));
    expect(screen.getByText(/hidden/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "收起内容" })).toBeInTheDocument();
  });

  it("requires confirmation before publishing and focuses cancel by default", async () => {
    drafts = [makeDraft()];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    await userEvent.click(screen.getByRole("button", { name: "发布到 GitHub" }));
    // 打开确认框时还没有任何发布请求。
    expect(publishMutateAsync).not.toHaveBeenCalled();

    const dialog = await screen.findByRole("dialog");
    expect(dialog).toHaveTextContent("确认发布到 GitHub？");
    expect(dialog).toHaveTextContent("owner/repo#42");
    expect(dialog).toHaveTextContent(/hidden/);

    const cancel = screen.getByRole("button", { name: "取消" });
    await waitFor(() => expect(cancel).toHaveFocus());

    await userEvent.click(screen.getByRole("button", { name: "确认发布到 GitHub" }));
    await waitFor(() => expect(publishMutateAsync).toHaveBeenCalledWith("draft-1"));
  });

  it("does not publish when the confirm dialog is cancelled", async () => {
    drafts = [makeDraft()];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    await userEvent.click(screen.getByRole("button", { name: "发布到 GitHub" }));
    await userEvent.click(await screen.findByRole("button", { name: "取消" }));

    expect(publishMutateAsync).not.toHaveBeenCalled();
  });

  it("rejects a pending draft with one click", async () => {
    drafts = [makeDraft()];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    await userEvent.click(screen.getByRole("button", { name: "拒绝" }));
    await waitFor(() => expect(rejectMutateAsync).toHaveBeenCalledWith("draft-1"));
  });

  it("hides publish/reject on expired drafts and explains why", () => {
    drafts = [makeDraft({ expired: true, remaining_seconds: 0 })];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.queryByRole("button", { name: "发布到 GitHub" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "拒绝" })).not.toBeInTheDocument();
    expect(screen.getByText("已过期")).toBeInTheDocument();
    // 过期卡片用「已过期」徽标，不再挂「待确认」徽标。
    expect(screen.queryByText("待确认")).not.toBeInTheDocument();
    expect(screen.getByText(/这条草稿已过期/)).toBeInTheDocument();
    // 过期 pending 不再算未决：标题切成记录视图，也不挂数量徽标。
    expect(screen.getByRole("heading", { name: /^GitHub 评论记录$/ })).toBeInTheDocument();
  });

  it("does not count expired pending drafts in the undecided badge", () => {
    drafts = [
      makeDraft({ id: "expired-1", expired: true, remaining_seconds: 0 }),
      makeDraft({ id: "live-1", expires_at: new Date(Date.now() + 3600_000).toISOString() }),
    ];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByRole("heading", { name: /^待确认的 GitHub 评论 1$/ })).toBeInTheDocument();
  });

  it("does not count sending drafts in the undecided badge", () => {
    drafts = [
      makeDraft({ id: "sending-1", status: "sending" }),
      makeDraft({ id: "failed-1", status: "failed", handled_at: new Date().toISOString() }),
    ];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByRole("heading", { name: /^GitHub 评论记录$/ })).toBeInTheDocument();
    expect(screen.queryByText("待确认")).not.toBeInTheDocument();
  });

  it("switches the heading to a record view when no draft is undecided", () => {
    drafts = [makeDraft({ id: "rejected-1", status: "rejected", handled_at: new Date().toISOString() })];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByRole("heading", { name: /^GitHub 评论记录$/ })).toBeInTheDocument();
    expect(screen.getByText(/不会发送到 GitHub/)).toBeInTheDocument();
  });

  it("offers only manual archive for unknown results (no retry)", async () => {
    drafts = [makeDraft({ status: "unknown", error_category: "unknown_result" })];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByRole("heading", { name: /^待核对的 GitHub 评论 1$/ })).toBeInTheDocument();
    expect(screen.getByText(/这些评论发送结果未确认，请先到 GitHub 核对/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "发布到 GitHub" })).not.toBeInTheDocument();
    expect(screen.getByText(/归档不会重发；若确认未发出，归档后可重新提请/)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "已核对，归档" }));
    await waitFor(() => expect(archiveMutateAsync).toHaveBeenCalledWith("draft-1"));
  });

  it("counts only confirmable drafts when an unknown draft is present", () => {
    drafts = [
      makeDraft({ id: "pending-1" }),
      makeDraft({ id: "unknown-1", status: "unknown", error_category: "unknown_result" }),
    ];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByRole("heading", { name: /^待确认的 GitHub 评论 1$/ })).toBeInTheDocument();
  });

  it("shows the mirror-pending hint after a successful publish", () => {
    drafts = [
      makeDraft({
        status: "published",
        mirror_pending: true,
        remote_comment_url: "https://github.com/owner/repo/issues/42#issuecomment-1",
      }),
    ];
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    expect(screen.getByText(/已发布，等待同步/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /查看远端评论/ })).toHaveAttribute(
      "href",
      "https://github.com/owner/repo/issues/42#issuecomment-1",
    );
  });

  it("highlights the deep-linked draft", () => {
    drafts = [makeDraft()];
    const { container } = renderWithRoute(
      <IssueCommentDrafts issueId="issue-1" focusDraftId="draft-1" />,
    );
    expect(container.querySelector(".ring-2")).not.toBeNull();
  });

  it("reports failure without auto-retrying and switches the dialog to a verification state", async () => {
    drafts = [makeDraft()];
    publishMutateAsync.mockRejectedValueOnce(new Error("boom"));
    renderWithRoute(<IssueCommentDrafts issueId="issue-1" />);

    await userEvent.click(screen.getByRole("button", { name: "发布到 GitHub" }));
    await userEvent.click(await screen.findByRole("button", { name: "确认发布到 GitHub" }));

    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    expect(publishMutateAsync).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("heading", { name: "发布结果待核对" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "确认发布到 GitHub" })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /到 GitHub 核对/ })).toHaveAttribute(
      "href",
      "https://github.com/owner/repo/issues/42",
    );

    const invalidateSpy = vi.spyOn(QueryClient.prototype, "invalidateQueries");
    await userEvent.click(screen.getByRole("button", { name: "刷新状态" }));
    await waitFor(() =>
      expect(screen.queryByRole("heading", { name: "发布结果待核对" })).not.toBeInTheDocument(),
    );
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: ["issues", "issue-1", "comment-drafts"],
    });
    invalidateSpy.mockRestore();
  });
});
