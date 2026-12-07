import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type InfiniteData,
  type Query,
} from "@tanstack/react-query";
import { attachmentApi } from "@/lib/api/attachments";
import { issueApi, type BatchCloseItem, type IssueListParams } from "@/lib/api/issues";
import { boardWorkflowStatusParamForStatusValue } from "@/lib/issue-workflow-status";
import { useEffect, useRef } from "react";

interface UseIssuesFilters {
  state?: string;
  q?: string;
  label?: string;
  source?: string;
  workflow_status?: string;
  sort?: string;
  page?: number;
  page_size?: number;
}

export function useIssues(projectId: string, filters: UseIssuesFilters = {}) {
  return useQuery({
    queryKey: [
      "projects",
      projectId,
      "issues",
      filters.state ?? "all",
      filters.q ?? "",
      filters.label ?? "",
      filters.source ?? "",
      filters.workflow_status ?? "",
      filters.sort ?? "updated_desc",
      filters.page ?? 1,
      filters.page_size ?? 20,
    ],
    queryFn: async () => {
      const res = await issueApi.list(projectId, filters);
      return res.data;
    },
    enabled: !!projectId,
  });
}

export function useInfiniteBoardIssues(
  projectId: string,
  workflowStatus: "" | "todo" | "in_progress" | "done",
  filters?: Pick<IssueListParams, "label" | "source">,
  pageSize = 20,
) {
  // 看板列 → 列表筛选参数的编码唯一出处是 boardWorkflowStatusParamForStatusValue：
  // "" 编码为 unset（与未设置列同源）；类型域外取值按旧语义兜底——真值发原值
  // 由后端等值过滤得空列表，假值回落 unset，不省略参数放宽成「全部 open issue」。
  const boardWorkflowStatusParam = boardWorkflowStatusParamForStatusValue(workflowStatus);
  return useInfiniteQuery({
    queryKey: [
      "projects",
      projectId,
      "issues",
      "board",
      workflowStatus,
      pageSize,
      filters?.label ?? "",
      filters?.source ?? "",
    ],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const res = await issueApi.list(projectId, {
        state: "open",
        workflow_status: boardWorkflowStatusParam ?? (workflowStatus || "unset"),
        page: pageParam,
        page_size: pageSize,
        ...(filters?.label ? { label: filters.label } : {}),
        ...(filters?.source ? { source: filters.source } : {}),
      });
      return res.data;
    },
    getNextPageParam: (lastPage) => {
      const totalPages = Math.max(
        Math.ceil(lastPage.total / lastPage.page_size),
        1,
      );
      return lastPage.page < totalPages ? lastPage.page + 1 : undefined;
    },
    enabled: !!projectId,
  });
}

export interface InfiniteIssueListFilters {
  state?: string;
  q?: string;
  label?: string;
  source?: string;
  workflow_status?: string;
  sort?: string;
}

/**
 * 详情页来源列表的无限滚动查询（page_size=20）。
 * queryKey 形状（key[3]="infinite"）必须被 isIssueListOrBoardQuery 识别，
 * 否则标记已读后列表里的未读标记不会清除。
 */
export function useInfiniteIssueList(
  projectId: string,
  filters: InfiniteIssueListFilters,
  options?: { enabled?: boolean },
) {
  return useInfiniteQuery({
    queryKey: [
      "projects",
      projectId,
      "issues",
      "infinite",
      filters.state ?? "all",
      filters.q ?? "",
      filters.label ?? "",
      filters.source ?? "",
      filters.workflow_status ?? "",
      filters.sort ?? "updated_desc",
    ],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const res = await issueApi.list(projectId, {
        ...filters,
        page: pageParam,
        page_size: 20,
      });
      return res.data;
    },
    getNextPageParam: (lastPage) => {
      const totalPages = Math.max(
        Math.ceil(lastPage.total / lastPage.page_size),
        1,
      );
      return lastPage.page < totalPages ? lastPage.page + 1 : undefined;
    },
    enabled: !!projectId && (options?.enabled ?? true),
  });
}

export function useIssueFilterOptions(projectId: string) {
  return useQuery({
    queryKey: ["projects", projectId, "issues", "filter-options"],
    queryFn: async () => {
      const res = await issueApi.filterOptions(projectId);
      return res.data;
    },
    enabled: !!projectId,
  });
}

export function useIssueRepoLabels(projectId: string) {
  return useQuery({
    queryKey: ["projects", projectId, "issues", "repo-labels"],
    queryFn: async () => {
      const res = await issueApi.repoLabels(projectId);
      return res.data;
    },
    enabled: !!projectId,
  });
}

export function useIssue(issueId: string) {
  return useQuery({
    queryKey: ["issues", issueId],
    queryFn: async () => {
      const res = await issueApi.get(issueId);
      return res.data;
    },
    enabled: !!issueId,
  });
}

export function useInfiniteIssueComments(issueId: string, pageSize = 20) {
  return useInfiniteQuery({
    queryKey: ["issues", issueId, "comments", "infinite", pageSize],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const res = await issueApi.comments(issueId, pageParam, pageSize);
      return res.data;
    },
    getNextPageParam: (lastPage) => {
      const totalPages = Math.max(
        Math.ceil(lastPage.total / lastPage.page_size),
        1,
      );
      return lastPage.page < totalPages ? lastPage.page + 1 : undefined;
    },
    enabled: !!issueId,
  });
}

export function useInfiniteIssueTimeline(issueId: string, pageSize = 20) {
  return useInfiniteQuery({
    queryKey: ["issues", issueId, "timeline", "infinite", pageSize],
    initialPageParam: 1,
    queryFn: async ({ pageParam }) => {
      const res = await issueApi.timeline(issueId, pageParam, pageSize);
      return res.data;
    },
    getNextPageParam: (lastPage) => {
      const totalPages = Math.max(
        Math.ceil(lastPage.total / lastPage.page_size),
        1,
      );
      return lastPage.page < totalPages ? lastPage.page + 1 : undefined;
    },
    enabled: !!issueId,
  });
}

export function useSyncProjectIssues(projectId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => issueApi.sync(projectId),
    // 同步逐条落库，报错时可能已有部分提交，按 settled 刷新而不是只在成功时
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
      queryClient.invalidateQueries({
        queryKey: ["projects", projectId, "issues", "filter-options"],
      });
      queryClient.invalidateQueries({
        queryKey: ["projects", projectId, "issues", "repo-labels"],
      });
      queryClient.invalidateQueries({ queryKey: ["projects"] });
      queryClient.invalidateQueries({ queryKey: ["projects", projectId] });
      queryClient.invalidateQueries({ queryKey: ["issues"] });
    },
  });
}

export function useCreateIssue(projectId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.create>[1]) =>
      issueApi.create(projectId, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
      queryClient.invalidateQueries({
        queryKey: ["projects", projectId, "issues", "filter-options"],
      });
      // 项目切换卡片展示的 issue_workflow_counts 来自项目列表
      queryClient.invalidateQueries({ queryKey: ["projects"], exact: true });
      queryClient.invalidateQueries({ queryKey: ["issues"] });
    },
  });
}

export function useUpdateIssue(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.update>[1]) =>
      issueApi.update(issueId, data),
    // GitHub Issue 更新先落库再拉远端时间线，部分提交后仍可能返回错误，按 settled 刷新
    onSettled: (_data, _error, variables) => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
        queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues", "filter-options"] });
      }
      // state 开/关变化会改变切换卡片上仅统计 open 的 issue_workflow_counts，与是否带 projectId 无关
      if (variables.state !== undefined) {
        queryClient.invalidateQueries({ queryKey: ["projects"], exact: true });
      }
    },
  });
}

export function useUploadIssueAsset(issueId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (formData: FormData) => issueApi.uploadAsset(issueId, formData),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
    },
  });
}

export function useUploadDraftIssueAsset(projectId: string) {
  return useMutation({
    mutationFn: (formData: FormData) => issueApi.uploadDraftAsset(projectId, formData),
  });
}

interface UploadIssueAttachmentInput {
  formData: FormData;
  onProgress?: (percent: number) => void;
}

export function useUploadIssueAttachment(issueId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ formData, onProgress }: UploadIssueAttachmentInput) =>
      attachmentApi.upload(issueId, formData, onProgress),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
    },
  });
}

export function useDeleteIssueAttachment(issueId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (attachmentId: string) => attachmentApi.delete(attachmentId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
    },
  });
}

export function useCreateIssueComment(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.createComment>[1]) =>
      issueApi.createComment(issueId, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      queryClient.invalidateQueries({ queryKey: ["issues", issueId, "comments"] });
      if (projectId) {
        queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
      }
    },
  });
}

/** 列表分页查询与看板无限滚动查询共用的缓存形态 */
type IssueListCache = PaginatedData<Issue> | InfiniteData<PaginatedData<Issue>>;

function isIssueListOrBoardQuery(query: Query): boolean {
  const key = query.queryKey;
  if (!Array.isArray(key) || key.length < 4) {
    return false;
  }
  if (key[0] !== "projects" || key[2] !== "issues") {
    return false;
  }
  if (key[3] === "board" || key[3] === "infinite") {
    return true;
  }
  if (
    key[3] === "filter-options" ||
    key[3] === "repo-labels"
  ) {
    return false;
  }
  return key.length >= 11;
}

function issueListBoardCacheFilter(projectId: string) {
  return {
    predicate: (query: Query) =>
      isIssueListOrBoardQuery(query) && query.queryKey[1] === projectId,
  };
}

function clearUnreadInListCache(data: IssueListCache, issueId: string): IssueListCache {
  if ("pages" in data) {
    return {
      ...data,
      pages: data.pages.map((page) => ({
        ...page,
        items: page.items.map((issue) =>
          issue.id === issueId ? { ...issue, unread_comments_count: 0 } : issue,
        ),
      })),
    };
  }
  return {
    ...data,
    items: data.items.map((issue) =>
      issue.id === issueId ? { ...issue, unread_comments_count: 0 } : issue,
    ),
  };
}

export function useMarkIssueRead(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => issueApi.markRead(issueId),
    onSuccess: () => {
      if (!projectId) {
        return;
      }
      // mark-read 成功后才动缓存，仅更新列表与看板查询
      queryClient.setQueriesData<IssueListCache>(
        issueListBoardCacheFilter(projectId),
        (data) => (data ? clearUnreadInListCache(data, issueId) : data),
      );
    },
  });
}

/** 详情页在 Issue 与评论都加载成功后标记已读；失败不推进 ref，便于重试 */
export function useMarkIssueReadWhenLoaded(
  issue: Issue | undefined,
  commentsLoaded: boolean,
  projectId?: string,
) {
  const markRead = useMarkIssueRead(issue?.id ?? "", projectId);
  const markedReadIssueIdRef = useRef<string | null>(null);

  useEffect(() => {
    if (!issue || issue.source !== "github") {
      return;
    }
    if (!commentsLoaded) {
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
}

export function useUpdateIssueInternalMeta(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.updateInternalMeta>[1]) =>
      issueApi.updateInternalMeta(issueId, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
        // 内部状态变化会改变切换卡片上的 issue_workflow_counts
        queryClient.invalidateQueries({ queryKey: ["projects"], exact: true });
      }
    },
  });
}

export function useReplaceIssueChecklist(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.replaceChecklist>[1]) =>
      issueApi.replaceChecklist(issueId, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({ queryKey: ["projects", projectId, "issues"] });
      }
    },
  });
}

export function useUpdateIssueWorkflowStatus() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({
      issueId,
      workflow_status,
    }: {
      issueId: string;
      projectId: string;
      workflow_status: "" | "todo" | "in_progress" | "done";
    }) => {
      return issueApi.updateInternalMeta(issueId, { workflow_status });
    },
    onSuccess: (_, variables) => {
      queryClient.invalidateQueries({
        queryKey: ["projects", variables.projectId, "issues"],
      });
      // 看板拖动改的是 workflow_status，同时刷新切换卡片上的计数
      queryClient.invalidateQueries({ queryKey: ["projects"], exact: true });
      queryClient.invalidateQueries({
        queryKey: ["issues", variables.issueId],
      });
    },
  });
}

/** 全局批量关闭前逐条校验：dry_run=true 只拿预览结论，不写库。 */
export function useBatchCloseDryRun() {
  return useMutation({
    mutationFn: async (items: BatchCloseItem[]) => {
      const res = await issueApi.batchClose({ items, dry_run: true });
      return res.data;
    },
  });
}

export function useBatchCloseIssues() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (items: BatchCloseItem[]) => {
      const res = await issueApi.batchClose({ items });
      return res.data;
    },
    onSuccess: () => {
      // 全局批量关闭跨项目生效：失效 ["projects"] 与 ["issues"] 覆盖列表、
      // 看板、详情，以及切换卡片上仅统计 open 的 issue_workflow_counts。
      queryClient.invalidateQueries({ queryKey: ["projects"] });
      queryClient.invalidateQueries({ queryKey: ["issues"] });
    },
  });
}

/** 看板「关闭全部」入口：翻页取 open+done 的 issue ID，最多 201 条用于超限判定。 */
export function useOpenDoneIssueIds(
  projectId: string,
  enabled: boolean,
  /** 每次打开弹窗递增的序号，作为查询键的一部分（INT-246） */
  openEpoch = 0,
) {
  return useQuery({
    // 打开序号进键：每次打开都是一次全新的取名单，react-query 不可能从缓存里
    // 拿出上一次的名单——重取失败时旧名单会把已拖出「已完成」但仍 open 的
    // 问题一起关掉（INT-246 审查）。
    queryKey: ["projects", projectId, "issues", "open-done-ids", openEpoch],
    queryFn: async () => {
      const ids: string[] = [];
      let page = 1;
      for (;;) {
        const res = await issueApi.list(projectId, {
          state: "open",
          workflow_status: "done",
          page,
          page_size: 100,
        });
        for (const item of res.data.items) {
          ids.push(item.id);
          if (ids.length > 200) return ids;
        }
        const totalPages = Math.max(
          Math.ceil(res.data.total / res.data.page_size),
          1,
        );
        if (page >= totalPages) return ids;
        page += 1;
      }
    },
    enabled: !!projectId && enabled,
  });
}

export function useUpsertIssueShipHook(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (data: Parameters<typeof issueApi.upsertShipHook>[1]) =>
      issueApi.upsertShipHook(issueId, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({
          queryKey: ["projects", projectId, "issues"],
        });
      }
    },
  });
}

export function useDeleteIssueShipHook(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => issueApi.deleteShipHook(issueId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({
          queryKey: ["projects", projectId, "issues"],
        });
      }
    },
  });
}

export function useAttachIssuePullRequest(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (url: string) => issueApi.attachPullRequest(issueId, url),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({
          queryKey: ["projects", projectId, "issues"],
        });
      }
    },
  });
}

export function useDetachIssuePullRequest(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (linkId: string) => issueApi.detachPullRequest(issueId, linkId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({
          queryKey: ["projects", projectId, "issues"],
        });
      }
    },
  });
}

export function useSyncIssuePullRequests(issueId: string, projectId?: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => issueApi.syncPullRequests(issueId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
      if (projectId) {
        queryClient.invalidateQueries({
          queryKey: ["projects", projectId, "issues"],
        });
      }
    },
  });
}
