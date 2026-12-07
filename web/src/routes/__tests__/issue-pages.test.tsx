import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import * as ReactRouter from "react-router";
import { MemoryRouter, Route, Routes } from "react-router";
import { vi } from "vitest";
import EditInternalIssuePage from "@/routes/projects/$id/issues/$iid/edit";
import IssueDetailPage from "@/routes/projects/$id/issues/$iid";
import NewInternalIssuePage from "@/routes/projects/$id/issues/new";
import IssuesPage from "@/routes/issues/index";
import { renderWithRoute, withTestQueryClient } from "@/test/render";
import { useProject, useProjects } from "@/lib/hooks/use-projects";
import {
  useIssues,
  useInfiniteIssueList,
  useIssue,
  useIssueFilterOptions,
  useIssueRepoLabels,
  useInfiniteIssueComments,
  useInfiniteIssueTimeline,
  useMarkIssueRead,
  useCreateIssue,
  useCreateIssueComment,
  useUploadDraftIssueAsset,
  useSyncProjectIssues,
  useUpdateIssue,
  useUpdateIssueInternalMeta,
  useReplaceIssueChecklist,
  useUploadIssueAsset,
  useUploadIssueAttachment,
  useDeleteIssueAttachment,
  useUpsertIssueShipHook,
  useDeleteIssueShipHook,
  useAttachIssuePullRequest,
  useDetachIssuePullRequest,
  useSyncIssuePullRequests,
} from "@/lib/hooks/use-issues";
import { useIssueChecklistSuggestions } from "@/lib/hooks/use-ai";
import {
  useRecommendations,
  useRestoreRecommendation,
} from "@/lib/hooks/use-recommendations";
import { useAuthStore } from "@/lib/store/auth-store";
import { makeEnvironment } from "@/test/threads";
import { GITHUB_LOCAL_ASSET_NOTICE } from "@/lib/utils/github-media-proxy";
import { toast } from "sonner";

function hasExactTextContent(text: string) {
  return (_: string, element: Element | null) =>
    element?.textContent === text &&
    Array.from(element.children).every((child) => child.textContent !== text);
}

/** 测试内展示当前 location 并提供真实返回按钮的探针 */
function HistoryProbe() {
  const location = ReactRouter.useLocation();
  const navigate = ReactRouter.useNavigate();
  return (
    <>
      <span data-testid="location-probe">
        {location.pathname}
        {location.search}
        {location.hash}
      </span>
      <button type="button" onClick={() => navigate(-1)}>
        history-back
      </button>
    </>
  );
}

function createDeferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((promiseResolve, promiseReject) => {
    resolve = promiseResolve;
    reject = promiseReject;
  });

  return { promise, resolve, reject };
}

function buildGitHubIssue(
  overrides: Partial<Issue> = {},
  githubOverrides: Partial<IssueGitHubMeta> = {},
): Issue {
  return {
    id: "issue-1",
    project_id: "proj-1",
    source: "github",
    sequence_number: 1,
    reference: `GH-${githubOverrides.number ?? 42}`,
    state: "open",
    state_reason: "",
    title: "Crash on launch",
    body: "",
    body_html: "",
    author: { login: "alice", avatar_url: "" },
    unread_comments_count: 0,
    created_at: "2026-04-10T10:00:00Z",
    updated_at: "2026-04-12T10:00:00Z",
    closed_at: null,
    github: {
      github_issue_id: 1001,
      github_node_id: "I_kw",
      number: 42,
      html_url: "https://github.com/acme/alpha/issues/42",
      author_association: "MEMBER",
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
      synced_at: "2026-04-12T10:05:00Z",
      ...githubOverrides,
    },
    ...overrides,
  };
}

function buildInternalIssue(overrides: Partial<Issue> = {}): Issue {
  return {
    id: "internal-issue-1",
    project_id: "proj-1",
    source: "internal",
    sequence_number: 7,
    reference: "INT-7",
    state: "open",
    state_reason: "",
    title: "补充站内发布提醒",
    body: "## 背景\n\n需要在版本发布后提醒测试同学。",
    body_html: "",
    author: { login: "alice", avatar_url: "" },
    unread_comments_count: 0,
    created_at: "2026-04-10T10:00:00Z",
    updated_at: "2026-04-12T10:00:00Z",
    closed_at: null,
    internal_meta: {
      workflow_status: "todo",
      progress_percent: 0,
      checklist_total: 0,
      checklist_done: 0,
      updated_at: "2026-04-12T10:00:00Z",
    },
    ...overrides,
  };
}

function buildIssuePullRequest(
  overrides: Partial<IssuePullRequest> = {},
): IssuePullRequest {
  return {
    id: "link-1",
    issue_id: "issue-1",
    provider: "github",
    repo_full_name: "acme/alpha",
    number: 123,
    html_url: "https://github.com/acme/alpha/pull/123",
    title: "Fix crash on launch",
    state: "open",
    is_draft: false,
    author_login: "bob",
    head_ref: "fix/crash",
    base_ref: "main",
    merged_at: null,
    closed_at: null,
    link_origin: "manual",
    synced_at: "2026-04-12T10:00:00Z",
    created_at: "2026-04-12T10:00:00Z",
    updated_at: "2026-04-12T10:00:00Z",
    ...overrides,
  };
}

vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
  },
}));

vi.mock("@/lib/hooks/use-projects", () => ({
  useProjects: vi.fn(),
  useProject: vi.fn(),
}));

vi.mock("@/lib/hooks/use-issues", async (importOriginal) => {
  const React = await import("react");
  const actual = await importOriginal<typeof import("@/lib/hooks/use-issues")>();
  const useMarkIssueRead = vi.fn();

  const useMarkIssueReadWhenLoaded = (
    issue: Issue | undefined,
    commentsLoaded: boolean,
    projectId?: string,
  ) => {
    const markRead = useMarkIssueRead(issue?.id ?? "", projectId);
    const markedReadIssueIdRef = React.useRef<string | null>(null);
    React.useEffect(() => {
      if (!issue || issue.source !== "github" || !commentsLoaded) {
        return;
      }
      if (markedReadIssueIdRef.current === issue.id) {
        return;
      }
      markedReadIssueIdRef.current = issue.id;
      markRead.mutate(undefined, {
        onError: () => {
          markedReadIssueIdRef.current = null;
        },
      });
    }, [issue, commentsLoaded, markRead]);
  };

  return {
    ...actual,
    useIssues: vi.fn(),
    useInfiniteIssueList: vi.fn(),
    useIssue: vi.fn(),
    useIssueFilterOptions: vi.fn(),
    useIssueRepoLabels: vi.fn(),
    useInfiniteIssueComments: vi.fn(),
    useInfiniteIssueTimeline: vi.fn(),
    useMarkIssueRead,
    useMarkIssueReadWhenLoaded,
    useCreateIssue: vi.fn(),
    useCreateIssueComment: vi.fn(),
    useUploadDraftIssueAsset: vi.fn(),
    useSyncProjectIssues: vi.fn(),
    useUpdateIssue: vi.fn(),
    useUpdateIssueInternalMeta: vi.fn(),
    useReplaceIssueChecklist: vi.fn(),
    useUploadIssueAsset: vi.fn(),
    useUploadIssueAttachment: vi.fn(),
    useDeleteIssueAttachment: vi.fn(),
    useUpsertIssueShipHook: vi.fn(),
    useDeleteIssueShipHook: vi.fn(),
    useAttachIssuePullRequest: vi.fn(),
    useDetachIssuePullRequest: vi.fn(),
    useSyncIssuePullRequests: vi.fn(),
  };
});

vi.mock("@/lib/hooks/use-ai", () => ({
  useAISettings: vi.fn(() => ({ data: { configured: false } })),
  useGenerateTitle: vi.fn(() => ({ mutate: vi.fn(), isPending: false })),
  useIssueChecklistSuggestions: vi.fn(),
}));

vi.mock("@/lib/hooks/use-issue-collab", () => ({
  useIssueCollab: vi.fn(() => ({
    data: { consensus: null, summary: null },
    isLoading: false,
  })),
}));

vi.mock("@/lib/hooks/use-issue-prompt", () => ({
  useIssuePrompts: vi.fn(),
  useIssuePromptList: vi.fn(() => [
    { id: "default", name: "默认", content: "请处理此问题" },
  ]),
  useUpdateIssuePrompts: vi.fn(),
}));

// 「启动线程…」入口只看是否有可操作环境；弹框内部查询由
// launch-issue-thread-dialog.test.tsx 覆盖，这里用桩验证接线。
const { useEnvironmentsMock, launchProps } = vi.hoisted(() => ({
  useEnvironmentsMock: vi.fn(),
  launchProps: {
    current: null as {
      open: boolean;
      projectId: string;
      issue: { id: string; reference: string; title: string };
      reason?: string;
    } | null,
  },
}));

vi.mock("@/lib/hooks/use-threads", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/hooks/use-threads")>()),
  useEnvironments: () => useEnvironmentsMock(),
}));

vi.mock("@/components/issues/launch-issue-thread-dialog", () => ({
  LaunchIssueThreadDialog: (props: {
    open: boolean;
    projectId: string;
    issue: { id: string; reference: string; title: string };
    reason?: string;
  }) => {
    launchProps.current = props;
    return props.open ? <div data-testid="launch-dialog" /> : null;
  },
}));

vi.mock("@/lib/hooks/use-recommendations", () => ({
  useRecommendations: vi.fn(() => ({ data: undefined })),
  useDeferRecommendation: vi.fn(() => ({
    mutateAsync: vi.fn(),
    isPending: false,
  })),
  useRestoreRecommendation: vi.fn(() => ({
    mutateAsync: vi.fn(),
    isPending: false,
  })),
  useRemoveRecommendation: vi.fn(() => ({
    mutateAsync: vi.fn(),
    isPending: false,
  })),
}));

vi.mock("@/lib/store/auth-store", () => ({
  useAuthStore: vi.fn(),
}));

/** 详情页来源抽屉按视口宽度决定点选后是否收起；matches 返回该查询是否命中 */
function stubViewportMatchMedia(matches: (query: string) => boolean) {
  Object.defineProperty(window, "matchMedia", {
    configurable: true,
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: matches(query),
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
}

function mockIssueDetailData() {
  vi.mocked(useIssues).mockReturnValue({
    data: {
      items: [
        buildGitHubIssue(
          {
            id: "issue-0",
            title: "Previous issue",
            reference: "GH-41",
            created_at: "2026-04-09T10:00:00Z",
            updated_at: "2026-04-09T10:00:00Z",
          },
          {
            github_issue_id: 1000,
            github_node_id: "I_kw0",
            number: 41,
            html_url: "https://github.com/acme/alpha/issues/41",
          },
        ),
        buildGitHubIssue(
          {
            id: "issue-1",
            title: "Crash on launch",
            reference: "GH-42",
            internal_meta: {
              workflow_status: "in_progress",
              progress_percent: 50,
              checklist_total: 2,
              checklist_done: 1,
              started_at: "2026-04-12T09:00:00Z",
              updated_at: "2026-04-12T09:00:00Z",
            },
          },
          {
            comments_count: 1,
          },
        ),
        buildGitHubIssue(
          {
            id: "issue-2",
            title: "Next issue",
            reference: "GH-43",
            created_at: "2026-04-13T10:00:00Z",
            updated_at: "2026-04-13T10:00:00Z",
          },
          {
            github_issue_id: 1002,
            github_node_id: "I_kw2",
            number: 43,
            html_url: "https://github.com/acme/alpha/issues/43",
            synced_at: "2026-04-13T10:05:00Z",
          },
        ),
      ],
      total: 3,
      page: 1,
      page_size: 20,
    },
    isLoading: false,
  } as unknown as ReturnType<typeof useIssues>);

  vi.mocked(useIssue).mockReturnValue({
    data: buildGitHubIssue(
      {
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        body: "## Steps\n\nOpen the app",
        body_html: "<h2>Steps</h2><p>Open the <strong>app</strong></p>",
        internal_meta: {
          workflow_status: "in_progress",
          progress_percent: 50,
          checklist_total: 2,
          checklist_done: 1,
          started_at: "2026-04-12T09:00:00Z",
          checklist_updated_at: "2026-04-12T09:00:00Z",
          updated_at: "2026-04-12T09:00:00Z",
          checklist: [
            { id: "chk-1", title: "复现问题", is_completed: true, sort_order: 0 },
            { id: "chk-2", title: "修复崩溃", is_completed: false, sort_order: 1 },
          ],
        },
      },
      {
        assignees: [{ login: "bob", avatar_url: "" }],
        labels: [{ name: "bug", color: "d73a4a", description: "" }],
        milestone: { number: 1, title: "1.0.1", state: "open", description: "" },
        reactions: {
          total_count: 1,
          "+1": 1,
          "-1": 0,
          laugh: 0,
          hooray: 0,
          confused: 0,
          heart: 0,
          rocket: 0,
          eyes: 0,
        },
        comments_count: 1,
      },
    ),
    isLoading: false,
  } as unknown as ReturnType<typeof useIssue>);

  vi.mocked(useInfiniteIssueComments).mockReturnValue({
    data: {
      pages: [
        {
          items: [
            {
              id: "comment-1",
              issue_id: "issue-1",
              source: "github",
              github_comment_id: 5001,
              github_node_id: "IC_kw",
              body: "Looks good",
              body_html: "<p>Looks <strong>good</strong></p>",
              html_url: "https://github.com/acme/alpha/issues/42#issuecomment-1",
              author: { login: "charlie", avatar_url: "" },
              author_association: "CONTRIBUTOR",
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
              created_at: "2026-04-11T10:00:00Z",
              updated_at: "2026-04-11T10:00:00Z",
            },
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
  } as unknown as ReturnType<typeof useInfiniteIssueComments>);

  vi.mocked(useInfiniteIssueTimeline).mockReturnValue({
    data: {
      pages: [
        {
          items: [
            {
              id: "event-1",
              issue_id: "issue-1",
              event_key: "gh:1",
              event_type: "closed",
              github_event_id: 1,
              actor: { login: "alice", avatar_url: "" },
              body: "",
              summary: "关闭了问题",
              payload: {},
              created_at: "2026-04-12T10:00:00Z",
            },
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
  } as unknown as ReturnType<typeof useInfiniteIssueTimeline>);
}

describe("Issue pages", () => {
  const writeText = vi.fn();
  const openWindow = vi.fn();
  const authState = {
    token: "jwt-token" as string | null,
    user: null as User | null,
    setAuth: vi.fn(),
    setUser: vi.fn(),
    logout: vi.fn(),
  };

  beforeEach(() => {
    authState.token = "jwt-token";
    useEnvironmentsMock.mockReset();
    useEnvironmentsMock.mockReturnValue({ data: [] });
    launchProps.current = null;
    vi.mocked(useAuthStore).mockImplementation(((selector?: (state: typeof authState) => unknown) =>
      selector ? selector(authState) : authState) as typeof useAuthStore);
    // attachmentApi.downloadUrl 等直接读 store.getState 的工具函数依赖此方法
    Object.assign(useAuthStore, { getState: () => authState });
    window.HTMLElement.prototype.scrollIntoView = vi.fn();
    writeText.mockResolvedValue(undefined);
    openWindow.mockReset();

    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });

    Object.defineProperty(window, "open", {
      configurable: true,
      value: openWindow,
    });

    vi.mocked(useProject).mockReturnValue({
      data: {
        id: "proj-1",
        user_id: "user-1",
        name: "Alpha App",
        description: "Release automation",
        github_owner: "acme",
        github_repo: "alpha",
        issue_sync: {
          status: "completed",
          last_synced_at: "2026-04-12T10:05:00Z",
          last_successful_sync_at: "2026-04-12T10:05:00Z",
          last_issue_updated_at: "2026-04-12T10:00:00Z",
          last_error: "",
        },
        created_at: "2026-04-10T10:00:00Z",
        updated_at: "2026-04-10T10:00:00Z",
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useProject>);

    vi.mocked(useProjects).mockReturnValue({
      data: {
        items: [
          {
            id: "proj-1",
            user_id: "user-1",
            name: "Alpha App",
            description: "Release automation",
            github_owner: "acme",
            github_repo: "alpha",
            issue_sync: {
              status: "completed",
              last_synced_at: "2026-04-12T10:05:00Z",
              last_successful_sync_at: "2026-04-12T10:05:00Z",
              last_issue_updated_at: "2026-04-12T10:00:00Z",
              last_error: "",
            },
            created_at: "2026-04-10T10:00:00Z",
            updated_at: "2026-04-10T10:00:00Z",
          },
        ],
        total: 1,
        page: 1,
        page_size: 100,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useProjects>);

    vi.mocked(useSyncProjectIssues).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useSyncProjectIssues>);
    vi.mocked(useCreateIssue).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useCreateIssue>);
    vi.mocked(useCreateIssueComment).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useCreateIssueComment>);
    vi.mocked(useUploadDraftIssueAsset).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUploadDraftIssueAsset>);
    vi.mocked(useUpdateIssue).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssue>);
    vi.mocked(useUpdateIssueInternalMeta).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssueInternalMeta>);
    vi.mocked(useUploadIssueAsset).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUploadIssueAsset>);
    vi.mocked(useUploadIssueAttachment).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUploadIssueAttachment>);
    vi.mocked(useDeleteIssueAttachment).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useDeleteIssueAttachment>);

    vi.mocked(useReplaceIssueChecklist).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useReplaceIssueChecklist>);
    vi.mocked(useUpsertIssueShipHook).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useUpsertIssueShipHook>);
    vi.mocked(useDeleteIssueShipHook).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useDeleteIssueShipHook>);
    vi.mocked(useAttachIssuePullRequest).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useAttachIssuePullRequest>);
    vi.mocked(useDetachIssuePullRequest).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useDetachIssuePullRequest>);
    vi.mocked(useSyncIssuePullRequests).mockReturnValue({
      mutateAsync: vi.fn(),
      isPending: false,
    } as unknown as ReturnType<typeof useSyncIssuePullRequests>);
    vi.mocked(useIssueChecklistSuggestions).mockReturnValue({
      mutateAsync: vi.fn().mockResolvedValue({
        items: [{ title: "补充复现路径" }, { title: "确认影响版本" }],
      }),
      isPending: false,
    } as unknown as ReturnType<typeof useIssueChecklistSuggestions>);

    vi.mocked(useIssueFilterOptions).mockReturnValue({
      data: {
        labels: ["bug"],
        assignees: ["bob"],
        milestones: ["1.0.1"],
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssueFilterOptions>);
    vi.mocked(useIssueRepoLabels).mockReturnValue({
      data: [{ name: "bug", color: "d73a4a", description: "" }],
      isLoading: false,
    } as unknown as ReturnType<typeof useIssueRepoLabels>);

    vi.mocked(useInfiniteIssueComments).mockReturnValue({
      data: {
        pages: [
          {
            items: [],
            total: 0,
            page: 1,
            page_size: 20,
          },
        ],
      },
      fetchNextPage: vi.fn(),
      hasNextPage: false,
      isFetchingNextPage: false,
      isLoading: false,
    } as unknown as ReturnType<typeof useInfiniteIssueComments>);

    vi.mocked(useInfiniteIssueTimeline).mockReturnValue({
      data: {
        pages: [
          {
            items: [],
            total: 0,
            page: 1,
            page_size: 20,
          },
        ],
      },
      fetchNextPage: vi.fn(),
      hasNextPage: false,
      isFetchingNextPage: false,
      isLoading: false,
    } as unknown as ReturnType<typeof useInfiniteIssueTimeline>);

    vi.mocked(useMarkIssueRead).mockReturnValue({
      mutate: vi.fn(),
    } as unknown as ReturnType<typeof useMarkIssueRead>);

    vi.mocked(useInfiniteIssueList).mockReturnValue({
      data: undefined,
      isLoading: false,
      isError: false,
      refetch: vi.fn(),
      fetchNextPage: vi.fn(),
      hasNextPage: false,
      isFetching: false,
      isFetchingNextPage: false,
    } as unknown as ReturnType<typeof useInfiniteIssueList>);

    // 默认宽屏（xl+）：useIsMobile(1280) 查询 (max-width: 1279px) 不命中
    stubViewportMatchMedia(() => false);

    vi.mocked(useRecommendations).mockReturnValue({
      data: undefined,
      isLoading: false,
    } as unknown as ReturnType<typeof useRecommendations>);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it("renders issue details with unified timeline", async () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1#timeline",
    });

    expect(screen.getByText("GH-42 Crash on launch")).toBeInTheDocument();
    expect(screen.getByText("负责人")).toBeInTheDocument();
    expect(screen.getAllByText("进度 50%").length).toBeGreaterThan(0);
    expect(screen.getByText("1/2 项完成")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "返回" })).toBeInTheDocument();
    expect(screen.getByText("关闭了问题")).toBeInTheDocument();
    expect(screen.getByText(hasExactTextContent("Looks good"))).toBeInTheDocument();
    expect(screen.getByText(hasExactTextContent("Open the app"))).toBeInTheDocument();
    const latestTimelineContent = screen.getByText(hasExactTextContent("Looks good"));
    const commentComposerHeading = screen.getByText("添加评论");
    expect(
      latestTimelineContent.compareDocumentPosition(commentComposerHeading) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "复制链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith(
        `${window.location.origin}/projects/proj-1/issues/issue-1#timeline`,
      ),
    );
    expect(toast.success).toHaveBeenCalledWith("已复制当前问题视图链接");

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "复制 GitHub 深链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith("https://github.com/acme/alpha/issues/42"),
    );
    expect(toast.success).toHaveBeenCalledWith("已复制 GitHub 深链接");
  });

  it("writes GitHub comments from the issue detail page", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const mutateAsync = vi.fn().mockResolvedValue({
      data: {
        id: "comment-2",
      },
    });
    vi.mocked(useCreateIssueComment).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useCreateIssueComment>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.type(screen.getByPlaceholderText("使用 Markdown 输入评论内容"), "需要补充日志");
    await user.click(screen.getByRole("button", { name: "发布评论" }));

    await waitFor(() => expect(mutateAsync).toHaveBeenCalledWith({ body: "需要补充日志" }));
    expect(toast.success).toHaveBeenCalledWith("评论已发布");
  });

  it("moves internal issue actions into the more menu", async () => {
    const internalIssue = buildInternalIssue();
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [internalIssue],
        total: 1,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);
    vi.mocked(useIssue).mockReturnValue({
      data: internalIssue,
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/internal-issue-1",
    });

    expect(screen.queryByRole("button", { name: "编辑问题" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "关闭问题" })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    expect(screen.getByRole("menuitem", { name: "编辑问题" })).toBeInTheDocument();
    expect(screen.getByRole("menuitem", { name: "关闭问题" })).toBeInTheDocument();
    // 无可操作环境时不出现「启动线程…」入口
    expect(
      screen.queryByRole("menuitem", { name: /启动线程/ }),
    ).not.toBeInTheDocument();
  });

  it("opens the launch dialog from the more menu when an environment is operable", async () => {
    mockIssueDetailData();
    useEnvironmentsMock.mockReturnValue({
      data: [makeEnvironment()],
    });

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    fireEvent.click(await screen.findByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: /启动线程/ }));

    expect(await screen.findByTestId("launch-dialog")).toBeInTheDocument();
    expect(launchProps.current).toMatchObject({
      open: true,
      projectId: "proj-1",
      issue: { id: "issue-1", reference: "GH-42", title: "Crash on launch" },
    });
    // 详情页入口不带推荐理由
    expect(launchProps.current?.reason).toBeUndefined();
  });

  it("renders the attachments card for internal issues", () => {
    const internalIssue = buildInternalIssue({
      attachments: [
        {
          id: "att-1",
          file_name: "复现视频.mp4",
          file_size: 2048,
          mime_type: "video/mp4",
          created_at: "2026-04-12T10:00:00Z",
          uploader: "alice",
          download_url: "/api/attachments/att-1/download",
        },
      ],
    });
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [internalIssue],
        total: 1,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);
    vi.mocked(useIssue).mockReturnValue({
      data: internalIssue,
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/internal-issue-1",
    });

    expect(screen.getByText("附件")).toBeInTheDocument();
    expect(screen.getByText("复现视频.mp4")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "上传附件" }),
    ).toBeInTheDocument();
  });

  it("does not render the attachments card for GitHub issues", () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.queryByText("附件")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "上传附件" }),
    ).not.toBeInTheDocument();
  });

  it("closes a GitHub issue from the more menu", async () => {
    mockIssueDetailData();
    const mutateAsync = vi.fn().mockResolvedValue({
      data: {
        ...buildGitHubIssue({ state: "closed" }),
      },
    });
    vi.mocked(useUpdateIssue).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "关闭问题" }));

    await waitFor(() => expect(mutateAsync).toHaveBeenCalledWith({ state: "closed" }));
    expect(toast.success).toHaveBeenCalledWith("问题已关闭");
  });

  it("updates GitHub labels from the issue detail page", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const mutateAsync = vi.fn().mockResolvedValue({
      data: buildGitHubIssue(),
    });
    vi.mocked(useIssueRepoLabels).mockReturnValue({
      data: [
        { name: "bug", color: "d73a4a", description: "" },
        { name: "ios", color: "0969da", description: "" },
      ],
      isLoading: false,
    } as unknown as ReturnType<typeof useIssueRepoLabels>);
    vi.mocked(useUpdateIssue).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "bug" }));
    await user.click(screen.getByRole("menuitemcheckbox", { name: "ios" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({ labels: ["bug", "ios"] }),
    );
    expect(toast.success).toHaveBeenCalledWith("标签已更新");
  });

  it("queues rapid GitHub label changes against the latest draft", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const firstUpdate = createDeferred<{ data: Issue }>();
    const mutateAsync = vi
      .fn()
      .mockImplementationOnce(() => firstUpdate.promise)
      .mockResolvedValue({ data: buildGitHubIssue() });

    vi.mocked(useIssueRepoLabels).mockReturnValue({
      data: [
        { name: "bug", color: "d73a4a", description: "" },
        { name: "ios", color: "0969da", description: "" },
        { name: "android", color: "2ea44f", description: "" },
      ],
      isLoading: false,
    } as unknown as ReturnType<typeof useIssueRepoLabels>);
    vi.mocked(useUpdateIssue).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "bug" }));
    await user.click(screen.getByRole("menuitemcheckbox", { name: "ios" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({ labels: ["bug", "ios"] }),
    );
    expect(mutateAsync).toHaveBeenCalledTimes(1);

    if (!screen.queryByRole("menuitemcheckbox", { name: "android" })) {
      await user.click(await screen.findByRole("button", { name: "bug, ios" }));
    }
    await user.click(screen.getByRole("menuitemcheckbox", { name: "android" }));

    expect(mutateAsync).toHaveBeenCalledTimes(1);

    firstUpdate.resolve({
      data: buildGitHubIssue(
        {},
        {
          labels: [
            { name: "bug", color: "d73a4a", description: "" },
            { name: "ios", color: "0969da", description: "" },
          ],
        },
      ),
    });

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenLastCalledWith({
        labels: ["bug", "ios", "android"],
      }),
    );
    expect(mutateAsync).toHaveBeenCalledTimes(2);
    expect(toast.success).toHaveBeenCalledWith("标签已更新");
  });

  it("supports direct comment anchors in unified timeline", async () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1#issuecomment-5001",
    });

    expect(screen.getByText(hasExactTextContent("Looks good"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "定位到评论 5001" })).toBeInTheDocument();
    expect(document.getElementById("issuecomment-5001")).toHaveClass("ring-2");

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "复制 GitHub 深链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith(
        "https://github.com/acme/alpha/issues/42#issuecomment-1",
      ),
    );
    expect(toast.success).toHaveBeenCalledWith("已复制 GitHub 深链接");

    fireEvent.click(screen.getByRole("button", { name: "复制评论 5001 的 GitHub 深链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith(
        "https://github.com/acme/alpha/issues/42#issuecomment-1",
      ),
    );
  });

  it("supports direct timeline anchors in unified timeline", async () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1#issueevent-1",
    });

    expect(screen.getByText("关闭了问题")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "定位到动态 1" })).toBeInTheDocument();
    expect(document.getElementById("issueevent-1")).toHaveClass("bg-primary/5");

    fireEvent.click(screen.getByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "复制 GitHub 深链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith("https://github.com/acme/alpha/issues/42"),
    );
    expect(toast.success).toHaveBeenCalledWith("当前动态没有精确 GitHub 链接，已复制问题链接");

    fireEvent.click(screen.getByRole("button", { name: "复制动态 1 的 GitHub 深链接" }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith("https://github.com/acme/alpha/issues/42"),
    );
  });

  it("saves checklist from the issue detail page", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const mutateAsync = vi.fn().mockResolvedValue({
      data: {
        workflow_status: "in_progress",
        progress_percent: 100,
        checklist_total: 2,
        checklist_done: 2,
        updated_at: "2026-04-12T10:00:00Z",
      },
    });
    vi.mocked(useReplaceIssueChecklist).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useReplaceIssueChecklist>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "编辑" }));
    const titleInput = screen.getByDisplayValue("修复崩溃");
    await user.clear(titleInput);
    await user.type(titleInput, "修复崩溃并回归");
    expect(screen.queryByRole("button", { name: "标记完成任务清单 2" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({
        items: [
          { id: "chk-1", title: "复现问题", is_completed: true },
          { id: "chk-2", title: "修复崩溃并回归", is_completed: false },
        ],
      }),
    );
    expect(toast.success).toHaveBeenCalledWith("任务清单已保存");
  });

  it("toggles checklist completion in browse mode", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const mutateAsync = vi.fn().mockResolvedValue({
      data: {
        workflow_status: "done",
        progress_percent: 100,
        checklist_total: 2,
        checklist_done: 2,
        updated_at: "2026-04-12T10:00:00Z",
      },
    });
    vi.mocked(useReplaceIssueChecklist).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useReplaceIssueChecklist>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.queryByDisplayValue("修复崩溃")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "标记完成任务清单 2" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({
        items: [
          { id: "chk-1", title: "复现问题", is_completed: true },
          { id: "chk-2", title: "修复崩溃", is_completed: true },
        ],
      }),
    );
  });

  it("preserves list filters when linking from the issues page to detail", async () => {
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [
          buildGitHubIssue(
            {
              id: "issue-1",
              body: "App crashes",
            },
            {
              labels: [{ name: "bug", color: "d73a4a", description: "" }],
              comments_count: 3,
            },
          ),
        ],
        total: 30,
        page: 2,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);

    renderWithRoute(<IssuesPage />, {
      path: "/projects/:id/issues",
      initialEntry:
        "/projects/proj-1/issues?state=open&q=crash&label=bug&source=github&sort=updated_desc&page=2",
    });

    await waitFor(() =>
      expect(screen.getByRole("link", { name: /GH-42 Crash on launch/i })).toHaveAttribute(
        "href",
        "/projects/proj-1/issues/issue-1?issue_state=open&issue_q=crash&issue_label=bug&issue_source=github&issue_sort=updated_desc&issue_page=2",
      ),
    );
  });

  it("renders the selected workflow status label in the issues filter", async () => {
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [
          buildGitHubIssue({
            id: "issue-1",
            body: "App crashes",
          }),
        ],
        total: 1,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);

    renderWithRoute(<IssuesPage />, {
      path: "/projects/:id/issues",
      initialEntry: "/projects/proj-1/issues?workflow_status=in_progress",
    });

    expect(screen.getByText("开发中")).toBeInTheDocument();
  });

  describe("issue detail source list (INT-231)", () => {
    function mockSourceListPages(pages: { items: Issue[]; total: number; page: number }[]) {
      vi.mocked(useInfiniteIssueList).mockReturnValue({
        data: { pages },
        isLoading: false,
        isError: false,
        refetch: vi.fn(),
        fetchNextPage: vi.fn(),
        hasNextPage: false,
        isFetching: false,
        isFetchingNextPage: false,
      } as unknown as ReturnType<typeof useInfiniteIssueList>);
    }

    function sourceIssue(id: string, reference: string, title: string, overrides: Partial<Issue> = {}) {
      return buildGitHubIssue({ id, reference, title, ...overrides });
    }

    it("hides the source list entry without source context", () => {
      mockIssueDetailData();

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry: "/projects/proj-1/issues/issue-1",
      });

      expect(screen.queryByRole("button", { name: /来源列表（快捷键/ })).not.toBeInTheDocument();
    });

    it("opens the source drawer from the edge handle and highlights the current issue", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-0", "GH-41", "Previous issue"),
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 3,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo&issue_label=bug",
      });

      // 默认收起：左缘把手在，面板处于收起态；点把手展开
      const handle = screen.getByRole("button", { name: /来源列表（快捷键/ });
      expect(handle).toHaveAttribute("aria-expanded", "false");
      expect(document.getElementById("issue-source-list-panel")).toHaveClass("invisible");

      fireEvent.click(handle);

      expect(handle).toHaveAttribute("aria-expanded", "true");
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");
      const list = screen.getByTestId("issue-source-list");
      expect(list).toBeInTheDocument();
      const current = within(list).getByRole("button", { current: true });
      expect(current).toHaveAttribute("data-issue-id", "issue-1");
      expect(within(list).getByText("GH-41")).toBeInTheDocument();
      expect(within(list).getByText("GH-43")).toBeInTheDocument();
    });

    it("renders the drawer while the issue is loading and keeps the same nodes after load", () => {
      // 回归 INT-242：旧结构下加载早退分支渲染 [Header, 骨架 div]，完成分支在
      // 同一位置渲染 [Header, 抽屉 div, 正文]，React 复用骨架 DOM 只改 className，
      // 抽屉外层从无平移变为 -translate-x-full + transition-transform，进页播
      // 一次收起过渡。修复后抽屉 JSX 提取为组件级变量，两个分支同一位置渲染，
      // 跨状态切换保持同一节点且无 className 跳变。
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [sourceIssue("issue-1", "GH-42", "Crash on launch")],
          total: 1,
          page: 1,
        },
      ]);
      // issue 详情加载中：hasSourceContext 为 true（issue === undefined 分支）
      vi.mocked(useIssue).mockReturnValue({
        data: undefined,
        isLoading: true,
      } as unknown as ReturnType<typeof useIssue>);

      const view = renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      // 加载态抽屉已在 DOM（收起态），可从把手打开列表
      const panelDuringLoading = document.getElementById("issue-source-list-panel");
      expect(panelDuringLoading).not.toBeNull();
      const outerDuringLoading = panelDuringLoading!.parentElement!;
      expect(outerDuringLoading).toHaveClass("absolute", "-translate-x-full");
      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));
      expect(panelDuringLoading).not.toHaveClass("invisible");
      expect(within(screen.getByTestId("issue-source-list")).getByText("GH-42")).toBeInTheDocument();
      // 收回去再切换，验证收起态跨状态切换不发生平移跳变
      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));
      expect(outerDuringLoading).toHaveClass("-translate-x-full");

      // 切到加载完成：抽屉面板与外层平移容器都是同一 DOM 节点，不是骨架节点复用；
      // 平移类保持 -translate-x-full，无从 none 到 -full 的过渡触发
      mockIssueDetailData();
      view.rerender(
        withTestQueryClient(
          <MemoryRouter initialEntries={["/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo"]}>
            <Routes>
              <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
            </Routes>
          </MemoryRouter>,
        ),
      );

      expect(screen.getByText("Crash on launch")).toBeInTheDocument();
      const panelAfterLoad = document.getElementById("issue-source-list-panel");
      expect(panelAfterLoad).toBe(panelDuringLoading);
      const outerAfterLoad = panelAfterLoad!.parentElement!;
      expect(outerAfterLoad).toBe(outerDuringLoading);
      expect(outerAfterLoad).toHaveClass("-translate-x-full");
      // 骨架容器（mx-auto）不再被抽屉复用（旧 bug 的复用路径）
      expect(outerAfterLoad).not.toHaveClass("mx-auto");
    });

    it("shows loaded/total counts in the drawer header and falls back to an em dash while loading", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 57,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo&issue_label=bug",
      });

      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));
      // 副行：来源描述带看板前缀 + 「已加载 / 总数」（total 取接口首页 total）；
      // 文本分跨两个 span，用整段 textContent 断言 p 元素
      expect(
        screen.getByText(hasExactTextContent("看板 · 待处理 · 标签 \"bug\" · 已加载 2 / 57")),
      ).toBeInTheDocument();
      // 把手角标与 aria-label 用已加载数
      expect(
        screen.getByRole("button", { name: "来源列表（快捷键 [），已加载 2 个" }),
      ).toBeInTheDocument();
    });

    it("shows an em dash count while the source list is loading", () => {
      mockIssueDetailData();
      vi.mocked(useInfiniteIssueList).mockReturnValue({
        data: undefined,
        isLoading: true,
        isError: false,
        refetch: vi.fn(),
        fetchNextPage: vi.fn(),
        hasNextPage: true,
        isFetching: false,
        isFetchingNextPage: false,
      } as unknown as ReturnType<typeof useInfiniteIssueList>);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));
      // 副行：来源描述带看板前缀 + 「—」占位（不报「0」，不暗示空列表是成功结果）
      expect(screen.getByText(hasExactTextContent("看板 · 待处理 · —"))).toBeInTheDocument();
      // 加载中把手无条数语义
      expect(
        screen.getByRole("button", { name: "来源列表（快捷键 [）" }),
      ).toHaveAttribute("aria-expanded", "true");
    });

    it("walks the source list with j/k via replace and returns through real history", async () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-0", "GH-41", "Previous issue"),
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 3,
          page: 1,
        },
      ]);

      // 真实历史：board → 详情（push）；j/k 用 replace 翻页，一次返回回到进入前位置链
      const { unmount } = render(
        withTestQueryClient(
          <MemoryRouter
            initialEntries={[
              "/board?project=proj-1",
              "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
            ]}
          >
            <Routes>
              <Route path="/board" element={<div data-testid="board-page" />} />
              <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
            </Routes>
            <HistoryProbe />
          </MemoryRouter>,
        ),
      );

      expect(screen.getByTestId("location-probe")).toHaveTextContent(
        "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      );

      fireEvent.keyDown(window, { key: "j" });
      await waitFor(() =>
        expect(screen.getByTestId("location-probe")).toHaveTextContent(
          "/projects/proj-1/issues/issue-2?issue_from=board&issue_workflow_status=todo",
        ),
      );

      fireEvent.keyDown(window, { key: "k" });
      await waitFor(() =>
        expect(screen.getByTestId("location-probe")).toHaveTextContent(
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
        ),
      );

      fireEvent.keyDown(window, { key: "j" });
      await waitFor(() =>
        expect(screen.getByTestId("location-probe")).toHaveTextContent("issues/issue-2"),
      );

      // 连续两次 replace 只占一个历史条目：回到进入前的看板
      fireEvent.click(screen.getByRole("button", { name: "history-back" }));
      await waitFor(() =>
        expect(screen.getByTestId("board-page")).toBeInTheDocument(),
      );

      unmount();
    });

    it("ignores j while an input is focused", async () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);

      render(
        withTestQueryClient(
          <MemoryRouter
            initialEntries={[
              "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
            ]}
          >
            <Routes>
              <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
            </Routes>
            <HistoryProbe />
          </MemoryRouter>,
        ),
      );

      const composer = screen.getByPlaceholderText("使用 Markdown 输入评论内容");
      composer.focus();
      // 真实按键从焦点元素冒泡到 window，target 是输入框
      fireEvent.keyDown(composer, { key: "j" });

      expect(screen.getByTestId("location-probe")).toHaveTextContent("issues/issue-1");
    });

    it("keeps the stale current issue in place when the query drops it", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-0", "GH-41", "Previous issue"),
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 3,
          page: 1,
        },
      ]);

      const view = renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      // 列表本体只在抽屉展开时可见：先点把手展开再切换数据
      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));

      // 查询移出 issue-1：issue-1 仍在原位置保留，带「已不符合来源条件」标记
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-0", "GH-41", "Previous issue"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);
      view.rerender(
        withTestQueryClient(
          <MemoryRouter initialEntries={["/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo"]}>
            <Routes>
              <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
            </Routes>
          </MemoryRouter>,
        ),
      );

      const list = screen.getByTestId("issue-source-list");
      const current = within(list).getByRole("button", { current: true });
      expect(current).toHaveAttribute("data-issue-id", "issue-1");
      expect(within(current).getByText("已不符合来源条件")).toBeInTheDocument();
      expect(within(list).getByText("GH-41")).toBeInTheDocument();
      expect(within(list).getByText("GH-43")).toBeInTheDocument();
    });

    it("keeps list source params when navigating with j", async () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);

      render(
        withTestQueryClient(
          <MemoryRouter
            initialEntries={[
              "/projects/proj-1/issues/issue-1?issue_state=open&issue_q=crash&issue_label=bug&issue_source=github&issue_sort=updated_desc&issue_page=2&comments_page=3",
            ]}
          >
            <Routes>
              <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
            </Routes>
            <HistoryProbe />
          </MemoryRouter>,
        ),
      );

      fireEvent.keyDown(window, { key: "j" });
      await waitFor(() =>
        expect(screen.getByTestId("location-probe")).toHaveTextContent(
          "issue_state=open&issue_q=crash&issue_label=bug&issue_source=github&issue_sort=updated_desc",
        ),
      );
      // issue_page 跟随目标所在页（第 1 页不编码）；comments_page/hash 不随翻页带入下一问题
      expect(screen.getByTestId("location-probe").textContent).not.toContain("issue_page");
      expect(screen.getByTestId("location-probe").textContent).not.toContain("comments_page");
    });

    it("toggles the source drawer with [ and closes it with Escape", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      const handle = screen.getByRole("button", { name: /来源列表（快捷键/ });
      const panel = () => document.getElementById("issue-source-list-panel");

      // ［ 打开
      fireEvent.keyDown(window, { key: "[" });
      expect(handle).toHaveAttribute("aria-expanded", "true");
      expect(panel()).not.toHaveClass("invisible");
      expect(screen.getByTestId("issue-source-list")).toBeInTheDocument();

      // 再按 ［ 收起
      fireEvent.keyDown(window, { key: "[" });
      expect(handle).toHaveAttribute("aria-expanded", "false");
      expect(panel()).toHaveClass("invisible");

      // Esc 在抽屉打开且无外来浮层时收起
      fireEvent.keyDown(window, { key: "[" });
      expect(panel()).not.toHaveClass("invisible");
      fireEvent.keyDown(window, { key: "Escape" });
      expect(handle).toHaveAttribute("aria-expanded", "false");
      expect(panel()).toHaveClass("invisible");
    });

    it("keeps the drawer open after selecting an issue in wide viewport", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));

      // 测试环境视口即宽屏（matchMedia 恒不匹配）：点选后抽屉保持打开便于逐条浏览
      fireEvent.click(
        within(screen.getByTestId("issue-source-list")).getByRole("button", {
          name: /GH-43/,
        }),
      );
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");
      expect(screen.getByTestId("issue-source-list")).toBeInTheDocument();
    });

    it("closes the drawer with Escape even when focus sits in an editable target", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [sourceIssue("issue-1", "GH-42", "Crash on launch")],
          total: 1,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      fireEvent.keyDown(window, { key: "[" });
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");

      // 抽屉无遮罩，焦点可落回正文输入框：Esc 收起抽屉优先于输入控件避让
      const textarea = document.createElement("textarea");
      document.body.appendChild(textarea);
      textarea.focus();
      fireEvent.keyDown(textarea, { key: "Escape" });

      expect(document.getElementById("issue-source-list-panel")).toHaveClass("invisible");
    });

    it("closes the drawer after selecting an issue on narrow viewports", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [
            sourceIssue("issue-1", "GH-42", "Crash on launch"),
            sourceIssue("issue-2", "GH-43", "Next issue"),
          ],
          total: 2,
          page: 1,
        },
      ]);

      // 窄屏 stub：(max-width: 1279px) 命中，useIsMobile(1280) 为 true；
      // beforeEach 会在下个用例恢复宽屏 stub
      stubViewportMatchMedia((query) => query.includes("max-width"));

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      fireEvent.click(screen.getByRole("button", { name: /来源列表（快捷键/ }));
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");

      fireEvent.click(
        within(screen.getByTestId("issue-source-list")).getByRole("button", {
          name: /GH-43/,
        }),
      );

      // 窄屏点选后抽屉收起
      expect(document.getElementById("issue-source-list-panel")).toHaveClass("invisible");
    });

    it("closes the drawer on pointer down outside and keeps the handle as the sole toggle", () => {
      mockIssueDetailData();
      mockSourceListPages([
        {
          items: [sourceIssue("issue-1", "GH-42", "Crash on launch")],
          total: 1,
          page: 1,
        },
      ]);

      renderWithRoute(<IssueDetailPage />, {
        path: "/projects/:id/issues/:iid",
        initialEntry:
          "/projects/proj-1/issues/issue-1?issue_from=board&issue_workflow_status=todo",
      });

      const handle = screen.getByRole("button", { name: /来源列表（快捷键/ });
      fireEvent.click(handle);
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");

      // 把手自身的 pointerdown 不触发外点关闭，开与关只归 toggle
      fireEvent.pointerDown(handle);
      expect(document.getElementById("issue-source-list-panel")).not.toHaveClass("invisible");

      // 点抽屉与把手之外（正文区域）收起
      fireEvent.pointerDown(document.body);
      expect(document.getElementById("issue-source-list-panel")).toHaveClass("invisible");
    });
  });

  it("preserves unsaved checklist edits when the issue refetches", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const issueState = {
      current: buildGitHubIssue(
        {
          id: "issue-1",
          title: "Crash on launch",
          reference: "GH-42",
          body: "## Steps\n\nOpen the app",
          body_html: "<h2>Steps</h2><p>Open the <strong>app</strong></p>",
          internal_meta: {
            workflow_status: "in_progress",
            progress_percent: 50,
            checklist_total: 2,
            checklist_done: 1,
            started_at: "2026-04-12T09:00:00Z",
            checklist_updated_at: "2026-04-12T09:00:00Z",
            updated_at: "2026-04-12T09:00:00Z",
            checklist: [
              { id: "chk-1", title: "复现问题", is_completed: true, sort_order: 0 },
              { id: "chk-2", title: "修复崩溃", is_completed: false, sort_order: 1 },
            ],
          },
        },
        {
          assignees: [{ login: "bob", avatar_url: "" }],
          labels: [{ name: "bug", color: "d73a4a", description: "" }],
          milestone: { number: 1, title: "1.0.1", state: "open", description: "" },
          reactions: {
            total_count: 1,
            "+1": 1,
            "-1": 0,
            laugh: 0,
            hooray: 0,
            confused: 0,
            heart: 0,
            rocket: 0,
            eyes: 0,
          },
          comments_count: 1,
        },
      ),
    };
    vi.mocked(useIssue).mockImplementation(
      () =>
        ({
          data: issueState.current,
          isLoading: false,
        }) as unknown as ReturnType<typeof useIssue>,
    );

    const view = renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "编辑" }));
    const titleInput = screen.getByDisplayValue("修复崩溃");
    await user.clear(titleInput);
    await user.type(titleInput, "修复崩溃并补充测试");

    issueState.current = buildGitHubIssue(
      {
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        body: "## Steps\n\nOpen the app",
        body_html: "<h2>Steps</h2><p>Open the <strong>app</strong></p>",
        updated_at: "2026-04-12T10:30:00Z",
        internal_meta: {
          workflow_status: "in_progress",
          progress_percent: 50,
          checklist_total: 2,
          checklist_done: 1,
          started_at: "2026-04-12T09:00:00Z",
          checklist_updated_at: "2026-04-12T10:30:00Z",
          updated_at: "2026-04-12T10:30:00Z",
          checklist: [
            { id: "chk-1", title: "复现问题", is_completed: true, sort_order: 0 },
            { id: "chk-2", title: "修复崩溃", is_completed: false, sort_order: 1 },
          ],
        },
      },
      {
        assignees: [{ login: "bob", avatar_url: "" }],
        labels: [{ name: "bug", color: "d73a4a", description: "" }],
        milestone: { number: 1, title: "1.0.1", state: "open", description: "" },
        reactions: {
          total_count: 1,
          "+1": 1,
          "-1": 0,
          laugh: 0,
          hooray: 0,
          confused: 0,
          heart: 0,
          rocket: 0,
          eyes: 0,
        },
        comments_count: 1,
      },
    );

    view.rerender(
      withTestQueryClient(
        <MemoryRouter initialEntries={["/projects/proj-1/issues/issue-1"]}>
          <Routes>
            <Route path="/projects/:id/issues/:iid" element={<IssueDetailPage />} />
          </Routes>
        </MemoryRouter>,
      ),
    );

    expect(screen.getByDisplayValue("修复崩溃并补充测试")).toBeInTheDocument();
  });

  it("renders sanitized raw html fallback when body_html is missing", async () => {
    mockIssueDetailData();

    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue(
        {
          body: '<img width="1000" height="700" alt="Image" src="https://github.com/user-attachments/assets/demo" /><script>alert(1)</script>',
          body_html: "",
        },
        {
          assignees: [{ login: "bob", avatar_url: "" }],
          labels: [{ name: "bug", color: "d73a4a", description: "" }],
          milestone: { number: 1, title: "1.0.1", state: "open", description: "" },
          reactions: {
            total_count: 1,
            "+1": 1,
            "-1": 0,
            laugh: 0,
            hooray: 0,
            confused: 0,
            heart: 0,
            rocket: 0,
            eyes: 0,
          },
          comments_count: 1,
        },
      ),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByRole("img", { name: "Image" })).toHaveAttribute(
      "src",
      "/api/github/media-proxy?url=https%3A%2F%2Fgithub.com%2Fuser-attachments%2Fassets%2Fdemo&token=jwt-token&v=2",
    );
    expect(document.querySelector("script")).toBeNull();
  });

  it("appends the auth token to proxy urls in rendered html", async () => {
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        body: "fallback",
        body_html:
          '<p><img alt="Rendered image" src="/api/github/media-proxy?url=https%3A%2F%2Fgithub.com%2Fuser-attachments%2Fassets%2Fdemo" /></p>',
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByRole("img", { name: "Rendered image" })).toHaveAttribute(
      "src",
      "/api/github/media-proxy?url=https%3A%2F%2Fgithub.com%2Fuser-attachments%2Fassets%2Fdemo&token=jwt-token&v=2",
    );
  });

  it("shows a notice when a github issue body references local issue assets", async () => {
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        body: "问题描述\n\n![clip](/api/issues/assets/asset-1/content)",
        body_html: '<p><img alt="Rendered image" src="https://github.com/acme/alpha/api/issues/assets/asset-1/content" /></p>',
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(
      screen.getByText(GITHUB_LOCAL_ASSET_NOTICE),
    ).toBeInTheDocument();
    expect(screen.getByRole("img", { name: "clip" })).toHaveAttribute(
      "src",
      "/api/issues/assets/asset-1/content?token=jwt-token",
    );
  });

  it("does not show the notice when only comments reference local issue assets", async () => {
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        body: "普通正文",
        body_html: "<p>普通正文</p>",
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useInfiniteIssueComments).mockReturnValue({
      data: {
        pages: [
          {
            items: [
              {
                id: "comment-1",
                issue_id: "issue-1",
                source: "github",
                github_comment_id: 5001,
                github_node_id: "IC_kw",
                body: "![clip](/api/issues/assets/comment-asset-1/content)",
                body_html: "<p>comment html</p>",
                html_url: "https://github.com/acme/alpha/issues/42#issuecomment-1",
                author: { login: "charlie", avatar_url: "" },
                author_association: "CONTRIBUTOR",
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
                created_at: "2026-04-11T10:00:00Z",
                updated_at: "2026-04-11T10:00:00Z",
              },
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
    } as unknown as ReturnType<typeof useInfiniteIssueComments>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(
      screen.queryByText(GITHUB_LOCAL_ASSET_NOTICE),
    ).not.toBeInTheDocument();
  });

  it("appends selected ai suggestions into checklist", async () => {
    const user = userEvent.setup();
    mockIssueDetailData();

    const replaceChecklistMutateAsync = vi.fn().mockResolvedValue({
      data: {
        workflow_status: "in_progress",
        progress_percent: 25,
        checklist_total: 4,
        checklist_done: 1,
        checklist: [],
      },
    });

    vi.mocked(useReplaceIssueChecklist).mockReturnValue({
      mutateAsync: replaceChecklistMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useReplaceIssueChecklist>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "智能识别任务清单建议" }));

    await waitFor(() => {
      expect(screen.getByText("清单建议")).toBeInTheDocument();
      expect(screen.getByText("补充复现路径")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "追加到任务清单" }));

    await waitFor(() =>
      expect(replaceChecklistMutateAsync).toHaveBeenCalledWith({
        items: [
          { id: "chk-1", title: "复现问题", is_completed: true },
          { id: "chk-2", title: "修复崩溃", is_completed: false },
          { id: undefined, title: "补充复现路径", is_completed: false },
          { id: undefined, title: "确认影响版本", is_completed: false },
        ],
      }),
    );
  });

  it("creates an internal issue from a dedicated page", async () => {
    const user = userEvent.setup();
    const navigate = vi.fn();
    const useNavigateSpy = vi.spyOn(ReactRouter, "useNavigate").mockReturnValue(navigate);
    const mutateAsync = vi.fn().mockResolvedValue({
      data: buildInternalIssue({ internal_meta: undefined }),
    });
    const uploadMutateAsync = vi.fn().mockResolvedValue({
      data: {
        id: "draft-asset-1",
        issue_id: "",
        file_name: "clip.png",
        mime_type: "image/png",
        file_size: 3,
        content_url: "/api/issues/assets/draft-asset-1/content",
        markdown: "![clip](/api/issues/assets/draft-asset-1/content)",
        created_at: "2026-04-12T10:00:00Z",
      },
    });
    vi.mocked(useCreateIssue).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useCreateIssue>);
    vi.mocked(useUploadDraftIssueAsset).mockReturnValue({
      mutateAsync: uploadMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUploadDraftIssueAsset>);

    renderWithRoute(<NewInternalIssuePage />, {
      path: "/projects/:id/issues/new",
      initialEntry:
        "/projects/proj-1/issues/new?project=proj-1&state=closed&q=ship&label=bug&source=github&workflow_status=done&sort=updated_asc&page=2",
    });

    const bodyInput = screen.getByLabelText("描述") as HTMLTextAreaElement;

    await user.type(screen.getByLabelText("标题"), "需要补充交付通知");
    await user.type(bodyInput, "## 验收\n\n完成后通知 QA");
    bodyInput.setSelectionRange(bodyInput.value.length, bodyInput.value.length);

    const imageFile = new File(["img"], "clip.png", { type: "image/png" });
    fireEvent.paste(bodyInput, {
      clipboardData: {
        items: [
          {
            type: imageFile.type,
            getAsFile: () => imageFile,
          },
        ],
      },
    });

    await waitFor(() => expect(uploadMutateAsync).toHaveBeenCalledTimes(1));
    const formData = uploadMutateAsync.mock.calls[0][0] as FormData;
    expect(formData.get("file")).toStrictEqual(imageFile);
    await waitFor(() =>
      expect(bodyInput).toHaveValue("## 验收\n\n完成后通知 QA![clip](/api/issues/assets/draft-asset-1/content)\n"),
    );
    await user.click(await screen.findByRole("button", { name: "创建问题" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({
        title: "需要补充交付通知",
        body: "## 验收\n\n完成后通知 QA![clip](/api/issues/assets/draft-asset-1/content)\n",
        workflow_status: "",
        source: "internal",
      }),
    );
    expect(toast.success).toHaveBeenCalledWith("内部问题已创建");
    // 新建问题没有真实来源列表，navigate 到无 issue_* 参数的详情
    expect(navigate).toHaveBeenCalledWith(
      {
        pathname: "/projects/proj-1/issues/internal-issue-1",
      },
      { replace: true },
    );
    useNavigateSpy.mockRestore();
  });

  it("edits an internal issue from a dedicated page", async () => {
    const user = userEvent.setup();
    const navigate = vi.fn();
    const useNavigateSpy = vi.spyOn(ReactRouter, "useNavigate").mockReturnValue(navigate);
    const mutateAsync = vi.fn().mockResolvedValue({
      data: buildInternalIssue({
        title: "补充回归通知",
        body: "更新后的描述",
      }),
    });
    const uploadMutateAsync = vi.fn().mockResolvedValue({
      data: {
        id: "asset-1",
        issue_id: "internal-issue-1",
        file_name: "clip.png",
        mime_type: "image/png",
        file_size: 3,
        content_url: "/api/issues/assets/asset-1/content",
        markdown: "![clip](/api/issues/assets/asset-1/content)",
        created_at: "2026-04-12T10:00:00Z",
      },
    });
    vi.mocked(useIssue).mockReturnValue({
      data: buildInternalIssue(),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useUpdateIssue).mockReturnValue({
      mutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUpdateIssue>);
    vi.mocked(useUploadIssueAsset).mockReturnValue({
      mutateAsync: uploadMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUploadIssueAsset>);

    renderWithRoute(<EditInternalIssuePage />, {
      path: "/projects/:id/issues/:iid/edit",
      initialEntry: "/projects/proj-1/issues/internal-issue-1/edit?issue_state=open",
    });

    const titleInput = screen.getByLabelText("标题");
    const bodyInput = screen.getByLabelText("描述") as HTMLTextAreaElement;

    await user.clear(titleInput);
    await user.type(titleInput, "补充回归通知");
    await user.clear(bodyInput);
    await user.type(bodyInput, "更新后的描述");
    bodyInput.setSelectionRange(bodyInput.value.length, bodyInput.value.length);

    const imageFile = new File(["img"], "clip.png", { type: "image/png" });
    fireEvent.paste(bodyInput, {
      clipboardData: {
        items: [
          {
            type: imageFile.type,
            getAsFile: () => imageFile,
          },
        ],
      },
    });

    await waitFor(() => expect(uploadMutateAsync).toHaveBeenCalledTimes(1));
    const formData = uploadMutateAsync.mock.calls[0][0] as FormData;
    expect(formData.get("file")).toStrictEqual(imageFile);

    await waitFor(() =>
      expect(bodyInput).toHaveValue("更新后的描述![clip](/api/issues/assets/asset-1/content)\n"),
    );
    await user.click(await screen.findByRole("button", { name: "保存修改" }));

    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith({
        title: "补充回归通知",
        body: "更新后的描述![clip](/api/issues/assets/asset-1/content)\n",
      }),
    );
    expect(toast.success).toHaveBeenCalledWith("内部问题已更新");
    expect(navigate).toHaveBeenCalledWith(
      {
        pathname: "/projects/proj-1/issues/internal-issue-1",
        search: "?issue_state=open",
      },
      { replace: true },
    );
    useNavigateSpy.mockRestore();
  });

  it("does not rewrite search params while typing a comment draft", async () => {
    mockIssueDetailData();
    const user = userEvent.setup();
    const setSearchParams = vi.fn();
    const useSearchParamsSpy = vi.spyOn(ReactRouter, "useSearchParams").mockReturnValue([
      new URLSearchParams("issue_state=open"),
      setSearchParams,
    ]);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.type(screen.getByPlaceholderText("使用 Markdown 输入评论内容"), "12 已修复");

    expect(setSearchParams).not.toHaveBeenCalled();
    useSearchParamsSpy.mockRestore();
  });

  it("shows ship hook section on issue detail page", () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByText("下次发货后")).toBeInTheDocument();
    expect(
      screen.getByText("该项目下一次成功发货时执行"),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "设置" })).toBeInTheDocument();

    const metadataTitle = screen.getByText("元数据");
    const shipHookTitle = screen.getByText("下次发货后");
    expect(metadataTitle.closest("[data-slot='card']")).not.toContainElement(
      shipHookTitle,
    );
    expect(
      metadataTitle.compareDocumentPosition(shipHookTitle) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      shipHookTitle.compareDocumentPosition(screen.getAllByText("任务清单")[0]) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("shows pending ship hook actions and saves configuration", async () => {
    const user = userEvent.setup();
    const upsertMutateAsync = vi.fn().mockResolvedValue({
      data: {
        status: "pending",
        comment_enabled: true,
        comment_body: "已随 {version} 发出。",
        close_enabled: true,
        workflow_enabled: true,
        workflow_status: "done",
      },
    });

    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        ship_hook: {
          status: "pending",
          comment_enabled: true,
          comment_body: "已随 {version} 发出。",
          close_enabled: true,
          workflow_enabled: true,
          workflow_status: "done",
        },
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useUpsertIssueShipHook).mockReturnValue({
      mutateAsync: upsertMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useUpsertIssueShipHook>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(
      screen.getByText("发评论、关闭、内部状态=已完成"),
    ).toBeInTheDocument();
    expect(screen.getByText("评论预览")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "修改" }));
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() =>
      expect(upsertMutateAsync).toHaveBeenCalledWith({
        comment_body: "已随 {version} 发出。",
        close: true,
        workflow_status: "done",
      }),
    );
    expect(toast.success).toHaveBeenCalledWith("已保存下次发货后动作");
  });

  it("cancels pending ship hook from issue detail page", async () => {
    const user = userEvent.setup();
    const deleteMutateAsync = vi.fn().mockResolvedValue({ data: null });

    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        ship_hook: {
          status: "pending",
          comment_enabled: false,
          close_enabled: true,
          workflow_enabled: false,
          workflow_status: "",
        },
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useDeleteIssueShipHook).mockReturnValue({
      mutateAsync: deleteMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useDeleteIssueShipHook>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "取消" }));

    await waitFor(() => expect(deleteMutateAsync).toHaveBeenCalled());
    expect(toast.success).toHaveBeenCalledWith("已取消");
  });

  it("shows running ship hook state without edit controls", () => {
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        ship_hook: {
          status: "running",
          comment_enabled: true,
          comment_body: "已随 {version} 发出。",
          close_enabled: false,
          workflow_enabled: false,
          workflow_status: "",
        },
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByText("正在执行发货后动作，请稍候")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "修改" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "取消" })).not.toBeInTheDocument();
  });

  it("shows linked pull requests with state badges on issue detail page", () => {
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        pull_requests: [
          buildIssuePullRequest({ is_draft: true }),
          buildIssuePullRequest({
            id: "link-2",
            number: 124,
            html_url: "https://github.com/acme/alpha/pull/124",
            title: "Refactor uploader",
            state: "merged",
            is_draft: false,
            author_login: "carol",
            head_ref: "refactor/uploader",
            merged_at: "2026-04-12T11:00:00Z",
          }),
        ],
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByText("实现 PR")).toBeInTheDocument();
    const link = screen.getByRole("link", {
      name: "acme/alpha#123 Fix crash on launch",
    });
    expect(link).toHaveAttribute(
      "href",
      "https://github.com/acme/alpha/pull/123",
    );
    expect(link).toHaveAttribute("target", "_blank");
    expect(screen.getByText("Draft")).toBeInTheDocument();
    expect(screen.getByText("Merged")).toBeInTheDocument();
    expect(screen.getByText("@bob · fix/crash → main")).toBeInTheDocument();
  });

  it("shows pull request empty state with attach input", () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    expect(screen.getByText("实现 PR")).toBeInTheDocument();
    expect(screen.getByText("暂无关联的 PR")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("粘贴 PR 链接")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "刷新 PR 状态" }),
    ).toBeDisabled();
  });

  it("attaches a pull request url from the issue detail page", async () => {
    const user = userEvent.setup();
    const attachMutateAsync = vi.fn().mockResolvedValue({
      data: buildIssuePullRequest(),
    });
    mockIssueDetailData();
    vi.mocked(useAttachIssuePullRequest).mockReturnValue({
      mutateAsync: attachMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useAttachIssuePullRequest>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.type(
      screen.getByPlaceholderText("粘贴 PR 链接"),
      "  https://github.com/acme/alpha/pull/123  ",
    );
    await user.click(screen.getByRole("button", { name: "添加 PR" }));

    await waitFor(() =>
      expect(attachMutateAsync).toHaveBeenCalledWith(
        "https://github.com/acme/alpha/pull/123",
      ),
    );
    expect(toast.success).toHaveBeenCalledWith("已关联 PR");
  });

  it("detaches a pull request after confirmation", async () => {
    const user = userEvent.setup();
    const detachMutateAsync = vi.fn().mockResolvedValue({ data: null });
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        pull_requests: [buildIssuePullRequest()],
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useDetachIssuePullRequest).mockReturnValue({
      mutateAsync: detachMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useDetachIssuePullRequest>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(
      screen.getByRole("button", { name: "移除 acme/alpha#123" }),
    );
    expect(screen.getByText("移除 PR 关联？")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "确认移除" }));

    await waitFor(() =>
      expect(detachMutateAsync).toHaveBeenCalledWith("link-1"),
    );
    expect(toast.success).toHaveBeenCalledWith("已移除关联");
  });

  it("syncs pull requests and lists per-row failures", async () => {
    const user = userEvent.setup();
    const syncMutateAsync = vi.fn().mockResolvedValue({
      data: {
        items: [],
        failures: [{ id: "link-1", error: "acme/alpha#123 拉取失败" }],
      },
    });
    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildGitHubIssue({
        id: "issue-1",
        title: "Crash on launch",
        reference: "GH-42",
        pull_requests: [buildIssuePullRequest()],
      }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);
    vi.mocked(useSyncIssuePullRequests).mockReturnValue({
      mutateAsync: syncMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useSyncIssuePullRequests>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await user.click(screen.getByRole("button", { name: "刷新 PR 状态" }));

    await waitFor(() => expect(syncMutateAsync).toHaveBeenCalled());
    expect(
      await screen.findByText("acme/alpha#123 拉取失败"),
    ).toBeInTheDocument();
    expect(toast.error).toHaveBeenCalledWith("1 个 PR 刷新失败");
  });

  it("shows pull request merged count on issues list", async () => {
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [
          buildGitHubIssue({
            id: "issue-prs",
            title: "Issue with PRs",
            reference: "GH-20",
            pull_request_summary: { total: 3, open: 1, merged: 2 },
          }),
        ],
        total: 1,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);

    renderWithRoute(<IssuesPage />, {
      path: "/projects/:id/issues",
      initialEntry: "/projects/proj-1/issues",
    });

    await waitFor(() =>
      expect(screen.getByText("2/3 已合并")).toBeInTheDocument(),
    );
  });

  it("shows pending and failed ship hook badges on issues list", async () => {
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [
          buildGitHubIssue({
            id: "issue-pending",
            title: "Pending hook issue",
            reference: "GH-10",
            ship_hook: {
              status: "pending",
              comment_enabled: false,
              close_enabled: true,
              workflow_enabled: false,
              workflow_status: "",
            },
          }),
          buildGitHubIssue({
            id: "issue-failed",
            title: "Failed hook issue",
            reference: "GH-11",
            ship_hook: {
              status: "fired",
              comment_enabled: true,
              close_enabled: false,
              workflow_enabled: false,
              workflow_status: "",
              version_number: "1.0.0",
              results: {
                comment: { ok: false, error: "failed" },
              },
            },
          }),
        ],
        total: 2,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);

    renderWithRoute(<IssuesPage />, {
      path: "/projects/:id/issues",
      initialEntry: "/projects/proj-1/issues",
    });

    await waitFor(() =>
      expect(screen.getByText("发货后")).toBeInTheDocument(),
    );
    expect(screen.getByText("钩子失败")).toBeInTheDocument();
  });

  it("shows unread comment counts next to the comment count on the list", async () => {
    vi.mocked(useIssues).mockReturnValue({
      data: {
        items: [
          buildGitHubIssue(
            {
              id: "issue-unread",
              title: "Unread issue",
              reference: "GH-20",
              unread_comments_count: 3,
            },
            { comments_count: 12 },
          ),
          buildGitHubIssue(
            {
              id: "issue-read",
              title: "Read issue",
              reference: "GH-21",
              unread_comments_count: 0,
            },
            { comments_count: 4 },
          ),
        ],
        total: 2,
        page: 1,
        page_size: 20,
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useIssues>);

    renderWithRoute(<IssuesPage />, {
      path: "/projects/:id/issues",
      initialEntry: "/projects/proj-1/issues",
    });

    const unreadCount = await screen.findByText("3 条新");
    // 「N 条新」用 GitHub 强调蓝，浅色 #0969da / 深色 #4493f8
    expect(unreadCount).toHaveClass("text-github-accent");
    expect(screen.getByText("12 条评论")).toBeInTheDocument();
    expect(screen.getByText("4 条评论")).toBeInTheDocument();
    expect(screen.queryByText(/条新/)).toBe(unreadCount);
  });

  it("marks a github issue read after issue and comments load", async () => {
    const markReadMutate = vi.fn();
    vi.mocked(useMarkIssueRead).mockReturnValue({
      mutate: markReadMutate,
    } as unknown as ReturnType<typeof useMarkIssueRead>);

    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await waitFor(() =>
      expect(screen.getByText("GH-42 Crash on launch")).toBeInTheDocument(),
    );
    expect(markReadMutate).toHaveBeenCalledTimes(1);
  });

  it("does not mark an internal issue read", async () => {
    const markReadMutate = vi.fn();
    vi.mocked(useMarkIssueRead).mockReturnValue({
      mutate: markReadMutate,
    } as unknown as ReturnType<typeof useMarkIssueRead>);

    mockIssueDetailData();
    vi.mocked(useIssue).mockReturnValue({
      data: buildInternalIssue({ id: "issue-1" }),
      isLoading: false,
    } as unknown as ReturnType<typeof useIssue>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await waitFor(() =>
      expect(screen.getByText("INT-7 补充站内发布提醒")).toBeInTheDocument(),
    );
    expect(markReadMutate).not.toHaveBeenCalled();
  });

  it("does not mark read while comments are still loading", async () => {
    const markReadMutate = vi.fn();
    vi.mocked(useMarkIssueRead).mockReturnValue({
      mutate: markReadMutate,
    } as unknown as ReturnType<typeof useMarkIssueRead>);

    mockIssueDetailData();
    vi.mocked(useInfiniteIssueComments).mockReturnValue({
      data: undefined,
      fetchNextPage: vi.fn(),
      hasNextPage: false,
      isFetchingNextPage: false,
      isLoading: true,
    } as unknown as ReturnType<typeof useInfiniteIssueComments>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await waitFor(() =>
      expect(screen.getByText("GH-42 Crash on launch")).toBeInTheDocument(),
    );
    expect(markReadMutate).not.toHaveBeenCalled();
  });

  it("shows a recommendation banner above the body card for a recommended issue", async () => {
    mockIssueDetailData();
    vi.mocked(useRecommendations).mockReturnValue({
      data: {
        items: [
          {
            issue: {
              id: "issue-1",
              project_id: "proj-1",
              project_name: "Alpha App",
              source: "github",
              sequence_number: 42,
              reference: "GH-42",
              title: "Crash on launch",
              state: "open",
              workflow_status: "todo",
            },
            reason: "先做这个能解锁后续工作",
            priority: "high",
            status: "active",
            deferred_at: null,
            defer_note: null,
            created_by: "ci-bot",
            created_at: "2026-08-22T00:00:00Z",
            updated_at: "2026-08-22T00:00:00Z",
            dependencies: [
              {
                issue_id: "dep-1",
                title: "前置任务",
                state: "closed",
                workflow_status: "done",
                project_id: "proj-1",
                sequence_number: 1,
                reference: "GH-41",
              },
            ],
          },
        ],
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useRecommendations>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    const banner = await screen.findByRole("region", { name: "推荐" });
    expect(within(banner).getByText("高优先级")).toBeInTheDocument();
    expect(
      within(banner).getByText("先做这个能解锁后续工作"),
    ).toBeInTheDocument();
    expect(
      within(banner).getByRole("link", { name: /GH-41/ }),
    ).toHaveAttribute("href", "/projects/proj-1/issues/dep-1");

    // 横幅位于正文卡片之前，而不是右侧元信息栏
    const title = screen.getByText("GH-42 Crash on launch");
    expect(
      banner.compareDocumentPosition(title) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("includes the recommendation reason when copying the prompt from the detail page", async () => {
    mockIssueDetailData();
    vi.mocked(useRecommendations).mockReturnValue({
      data: {
        items: [
          {
            issue: {
              id: "issue-1",
              project_id: "proj-1",
              project_name: "Alpha App",
              source: "github",
              sequence_number: 42,
              reference: "GH-42",
              title: "Crash on launch",
              state: "open",
              workflow_status: "todo",
            },
            reason: "先做这个能解锁后续工作",
            priority: "high",
            status: "active",
            deferred_at: null,
            defer_note: null,
            created_by: "ci-bot",
            created_at: "2026-08-22T00:00:00Z",
            updated_at: "2026-08-22T00:00:00Z",
            dependencies: [],
          },
        ],
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useRecommendations>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    // 复制入口已从正文挪进「更多」菜单；推荐理由照常附加在引用块里
    fireEvent.click(await screen.findByRole("button", { name: "更多" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "复制提示词" }));

    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith(
        `请处理此问题

> 以下信息由 Fast Ship 附加。请通过已连接的 Fast Ship MCP 处理该问题。
> 先调用 fastship_get_issue 核对项目与问题，并读协作区与相关评论（fastship_list_comments）。
> 未连接 Fast Ship MCP 或没有所需工具时，提示用户连接或更新 Fast Ship MCP，然后停在当前步骤；不要索取 API Key，也不要安装技能或脚本。
> 收到 insufficient_scope 就提示用户为该项目重新授权读写，等新授权完成后再继续；不要用原令牌反复重试。
> 确认开工后调用 fastship_set_workflow_status 置 in_progress。
> 仅在用户确认决策后调用 fastship_set_collab_document 写共识：写前先重读，用户已清空的内容不要写回。
> 仅在用户允许且确实创建了 PR 时调用 fastship_attach_pull_request 关联并读回确认；PR 合并后调用 fastship_sync_pull_requests 并检查 failures。无 PR 的任务跳过这两步。
> 交付后写一段用户能读懂的前后变化总结（fastship_set_collab_document，kind=summary）：总结同样先读后写，不要覆盖用户已清空的内容；置 done 并读回。
> 置 done 不代表获准关单、提交或推送代码。
> 项目ID：proj-1
> 问题ID：issue-1
> 推荐理由：先做这个能解锁后续工作`,
      ),
    );
  });

  it("does not show the recommendation banner for a non-recommended issue", async () => {
    mockIssueDetailData();

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    await screen.findByText("GH-42 Crash on launch");
    expect(
      screen.queryByRole("region", { name: "推荐" }),
    ).not.toBeInTheDocument();
  });

  it("shows a muted deferred banner for a deferred recommendation and restores it", async () => {
    mockIssueDetailData();
    const restoreMutateAsync = vi.fn().mockResolvedValue(undefined);
    vi.mocked(useRestoreRecommendation).mockReturnValue({
      mutateAsync: restoreMutateAsync,
      isPending: false,
    } as unknown as ReturnType<typeof useRestoreRecommendation>);
    vi.mocked(useRecommendations).mockReturnValue({
      data: {
        items: [
          {
            issue: {
              id: "issue-1",
              project_id: "proj-1",
              project_name: "Alpha App",
              source: "github",
              sequence_number: 42,
              reference: "GH-42",
              title: "Crash on launch",
              state: "open",
              workflow_status: "todo",
            },
            reason: "先做这个能解锁后续工作",
            priority: "high",
            status: "deferred",
            deferred_at: "2026-08-20T00:00:00Z",
            defer_note: "等上游接口定稿",
            created_by: "ci-bot",
            created_at: "2026-08-22T00:00:00Z",
            updated_at: "2026-08-22T00:00:00Z",
            dependencies: [],
          },
        ],
      },
      isLoading: false,
    } as unknown as ReturnType<typeof useRecommendations>);

    renderWithRoute(<IssueDetailPage />, {
      path: "/projects/:id/issues/:iid",
      initialEntry: "/projects/proj-1/issues/issue-1",
    });

    // 延后态展示灰色横幅（延后时间 + 备注），而不是紫色推荐横幅
    const banner = await screen.findByRole("region", { name: "已延后推荐" });
    expect(within(banner).getByText(/已延后 · /)).toBeInTheDocument();
    expect(within(banner).getByText("等上游接口定稿")).toBeInTheDocument();
    expect(
      screen.queryByRole("region", { name: "推荐" }),
    ).not.toBeInTheDocument();

    fireEvent.click(
      within(banner).getByRole("button", { name: "移回推荐" }),
    );

    await waitFor(() =>
      expect(restoreMutateAsync).toHaveBeenCalledWith("issue-1"),
    );
    await waitFor(() =>
      expect(toast.success).toHaveBeenCalledWith("已移回推荐"),
    );
  });
});
