import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  BoardIssueCard,
  BoardIssueCardOverlay,
} from "./board-issue-card";

const { mockUseDraggable } = vi.hoisted(() => ({
  mockUseDraggable: vi.fn(),
}));

vi.mock("@dnd-kit/core", () => ({
  useDraggable: mockUseDraggable,
}));

const issue: Issue = {
  id: "issue-1",
  project_id: "project-1",
  source: "github",
  sequence_number: 1,
  reference: "GH-1",
  state: "open",
  state_reason: "",
  title: "图片上传测试",
  body: "",
  body_html: "",
  author: {
    login: "gitbobobo",
    avatar_url: "",
  },
  unread_comments_count: 0,
  closed_at: null,
  created_at: "2026-05-14T12:00:00Z",
  updated_at: "2026-05-14T12:00:00Z",
  internal_meta: {
    workflow_status: "in_progress",
    progress_percent: null,
    checklist_total: 0,
    checklist_done: 0,
    labels: [],
  },
  github: {
    github_issue_id: 1,
    github_node_id: "node-1",
    number: 1,
    html_url: "https://github.com/gitbobobo/fast_ship/issues/1",
    author_association: "OWNER",
    assignees: [],
    labels: [],
    reactions: {
      total_count: 0,
      "+1": 0,
      "-1": 0,
      laugh: 0,
      hooray: 0,
      confused: 0,
      heart: 0,
      rocket: 0,
      eyes: 0,
    },
    comments_count: 0,
    locked: false,
    active_lock_reason: "",
    synced_at: "2026-05-14T12:00:00Z",
  },
};

function renderInRouter(ui: React.ReactElement) {
  return render(<MemoryRouter>{ui}</MemoryRouter>);
}

function getCardElement() {
  const link = screen.getByRole("link", { name: `${issue.reference} ${issue.title}` });
  return link.closest("div.group");
}

describe("BoardIssueCard", () => {
  beforeEach(() => {
    mockUseDraggable.mockReset();
    mockUseDraggable.mockReturnValue({
      attributes: {},
      listeners: {},
      setNodeRef: vi.fn(),
      transform: null,
      isDragging: false,
    });
  });

  it("does not move the source card while dragging", () => {
    mockUseDraggable.mockReturnValue({
      attributes: {},
      listeners: {},
      setNodeRef: vi.fn(),
      transform: { x: 140, y: 12, scaleX: 1, scaleY: 1 },
      isDragging: true,
    });

    renderInRouter(<BoardIssueCard issue={issue} />);

    const card = getCardElement();

    expect(card).toHaveClass("invisible");
    expect(card).not.toHaveAttribute("style");
  });

  it("keeps the drag transform on the live draggable card before pickup", () => {
    mockUseDraggable.mockReturnValue({
      attributes: {},
      listeners: {},
      setNodeRef: vi.fn(),
      transform: { x: 140, y: 12, scaleX: 1, scaleY: 1 },
      isDragging: false,
    });

    renderInRouter(<BoardIssueCard issue={issue} />);

    const card = getCardElement();

    expect(card).toHaveStyle({
      transform: "translate3d(140px, 12px, 0)",
    });
  });

  it("renders the overlay without attaching draggable state", () => {
    renderInRouter(<BoardIssueCardOverlay issue={issue} />);

    const card = getCardElement();

    expect(mockUseDraggable).not.toHaveBeenCalled();
    expect(card).toHaveClass("pointer-events-none");
    expect(card).not.toHaveClass("invisible");
  });

  it("renders issue title and author without status badges", () => {
    renderInRouter(<BoardIssueCard issue={issue} />);

    expect(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` })).toBeInTheDocument();
    expect(screen.getByText("GH-1")).toBeInTheDocument();
    expect(screen.getByText("@gitbobobo")).toBeInTheDocument();
    expect(screen.queryByText("GitHub")).not.toBeInTheDocument();
    expect(screen.queryByText("Open")).not.toBeInTheDocument();
    expect(screen.queryByText("开发中")).not.toBeInTheDocument();
  });

  it("clamps the title to two lines by default (compact tier)", () => {
    renderInRouter(<BoardIssueCard issue={issue} />);

    expect(
      screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }),
    ).toHaveClass("line-clamp-2");
    expect(
      screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }),
    ).not.toHaveClass("line-clamp-3");
  });

  it("clamps the title to three lines in the wide tier", () => {
    renderInRouter(<BoardIssueCard issue={issue} titleLineClamp={3} />);

    expect(
      screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }),
    ).toHaveClass("line-clamp-3");
    expect(
      screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }),
    ).not.toHaveClass("line-clamp-2");
  });

  it("keeps the overlay title clamp in the same tier as the live card", () => {
    renderInRouter(<BoardIssueCardOverlay issue={issue} titleLineClamp={3} />);

    expect(
      screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }),
    ).toHaveClass("line-clamp-3");
  });

  it("renders INT- reference for internal issues", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          source: "internal",
          reference: "INT-3",
          github: undefined,
        }}
      />,
    );

    expect(screen.getByText("INT-3")).toBeInTheDocument();
  });

  it("shows github icon next to the author for github issues", () => {
    renderInRouter(<BoardIssueCard issue={issue} />);

    const icon = screen.getByRole("img", { name: "GitHub" });
    const author = screen.getByText("@gitbobobo");

    // 图标渲染在作者左侧的同一行
    expect(icon.parentElement).toBe(author.parentElement);
    expect(icon.nextElementSibling).toBe(author);
  });

  it("does not show github icon for internal issues", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          source: "internal",
          github: undefined,
          internal_meta: {
            ...issue.internal_meta!,
            labels: [],
          },
        }}
      />,
    );

    expect(screen.queryByRole("img", { name: "GitHub" })).not.toBeInTheDocument();
  });

  it("renders pending ship hook badge", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          ship_hook: {
            status: "pending",
            comment_enabled: false,
            close_enabled: true,
            workflow_enabled: false,
            workflow_status: "",
          },
        }}
      />,
    );
    expect(screen.getByText("发货后")).toBeInTheDocument();
  });

  it("renders failed ship hook badge", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          ship_hook: {
            status: "fired",
            comment_enabled: false,
            close_enabled: true,
            workflow_enabled: false,
            workflow_status: "",
            version_number: "1.0.0",
            results: {
              close: { ok: false, error: "already closed" },
            },
          },
        }}
      />,
    );
    expect(screen.getByText("钩子失败")).toBeInTheDocument();
  });

  it("renders merged count badge when pull request summary exists", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          pull_request_summary: { total: 3, open: 1, merged: 2 },
        }}
      />,
    );

    expect(screen.getByText("2/3 已合并")).toBeInTheDocument();
  });

  it("hides the merged count badge without linked pull requests", () => {
    renderInRouter(
      <BoardIssueCard
        issue={{
          ...issue,
          pull_request_summary: { total: 0, open: 0, merged: 0 },
        }}
      />,
    );

    expect(screen.queryByText(/已合并/)).not.toBeInTheDocument();
  });

  it("attaches draggable attributes to the whole card", () => {
    mockUseDraggable.mockReturnValue({
      attributes: {
        tabIndex: 0,
        "aria-roledescription": "draggable",
      },
      listeners: {},
      setNodeRef: vi.fn(),
      transform: null,
      isDragging: false,
    });

    renderInRouter(<BoardIssueCard issue={issue} />);

    const card = getCardElement();

    expect(card).toHaveAttribute("tabindex", "0");
    expect(card).toHaveAttribute("aria-roledescription", "draggable");
  });

  it("does not start dragging when pressing the issue link", () => {
    const onPointerDown = vi.fn();
    mockUseDraggable.mockReturnValue({
      attributes: {},
      listeners: {
        onPointerDown,
      },
      setNodeRef: vi.fn(),
      transform: null,
      isDragging: false,
    });

    renderInRouter(<BoardIssueCard issue={issue} />);

    fireEvent.pointerDown(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` }));

    expect(onPointerDown).not.toHaveBeenCalled();
  });

  describe("detail link source context", () => {
    it("keeps a plain detail link without a column context provider", () => {
      renderInRouter(<BoardIssueCard issue={issue} />);

      expect(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` })).toHaveAttribute(
        "href",
        "/projects/project-1/issues/issue-1",
      );
    });

    it("encodes the column status and active filters into the link search", () => {
      renderInRouter(
        <BoardIssueCard
          issue={issue}
          getColumnContext={() => ({
            workflowStatus: "in_progress",
            label: "bug",
            source: "github",
          })}
        />,
      );

      expect(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` })).toHaveAttribute(
        "href",
        "/projects/project-1/issues/issue-1?issue_from=board&issue_workflow_status=in_progress&issue_label=bug&issue_source=github",
      );
    });

    it("drops label/source params when the column filter is all and encodes unset columns", () => {
      renderInRouter(
        <BoardIssueCard
          issue={{ ...issue, internal_meta: { ...issue.internal_meta!, workflow_status: "" } }}
          getColumnContext={() => ({
            workflowStatus: "unset",
            label: "",
            source: "all",
          })}
        />,
      );

      expect(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` })).toHaveAttribute(
        "href",
        "/projects/project-1/issues/issue-1?issue_from=board&issue_workflow_status=unset",
      );
    });

    it("keeps a plain detail link when the column context is unknown", () => {
      renderInRouter(<BoardIssueCard issue={issue} getColumnContext={() => null} />);

      expect(screen.getByRole("link", { name: `${issue.reference} ${issue.title}` })).toHaveAttribute(
        "href",
        "/projects/project-1/issues/issue-1",
      );
    });
  });

  describe("unread comments", () => {
    it("outlines the card in github blue and names the unread state", () => {
      renderInRouter(
        <BoardIssueCard issue={{ ...issue, unread_comments_count: 3 }} />,
      );

      const card = getCardElement();

      expect(card).toHaveClass("outline-github-accent");
      expect(card).toHaveAttribute(
        "aria-label",
        `${issue.reference} ${issue.title}，有未读评论`,
      );
    });

    it("keeps the default border once everything is read", () => {
      renderInRouter(<BoardIssueCard issue={issue} />);

      const card = getCardElement();

      expect(card).not.toHaveClass("outline-github-accent");
      expect(card).not.toHaveAttribute("aria-label");
    });

    it("ignores unread counts on internal issues", () => {
      renderInRouter(
        <BoardIssueCard
          issue={{
            ...issue,
            source: "internal",
            github: undefined,
            unread_comments_count: 5,
          }}
        />,
      );

      const card = getCardElement();

      expect(card).not.toHaveClass("outline-github-accent");
      expect(card).not.toHaveAttribute("aria-label");
    });

    it("keeps the unread outline on the drag overlay", () => {
      renderInRouter(
        <BoardIssueCardOverlay issue={{ ...issue, unread_comments_count: 2 }} />,
      );

      expect(getCardElement()).toHaveClass("outline-github-accent");
    });
  });

  // 批量复制已随看板多选一并移除：卡片不再渲染勾选框，修饰键点击回归原生行为。
  describe("no multi-select affordance", () => {
    it("never renders a checkbox and does not preventDefault modifier clicks", () => {
      mockUseDraggable.mockReturnValue({
        attributes: {},
        listeners: {},
        setNodeRef: vi.fn(),
        transform: null,
        isDragging: false,
      });

      renderInRouter(<BoardIssueCard issue={issue} />);

      expect(screen.queryByRole("checkbox")).not.toBeInTheDocument();

      const card = getCardElement() as HTMLElement;
      const clickEvent = new MouseEvent("click", {
        bubbles: true,
        cancelable: true,
        ctrlKey: true,
      });
      card.dispatchEvent(clickEvent);
      expect(clickEvent.defaultPrevented).toBe(false);
    });
  });
});
