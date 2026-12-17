import type { components } from "@/types/api.gen";
import { api } from "./client";

/**
 * Issue 域契约类型直接引用 api.gen.ts；query 参数（IssueListParams）契约
 * 内联、无 schema，保留手写。
 */
type Schemas = components["schemas"];

export interface IssueListParams {
  state?: string;
  q?: string;
  label?: string;
  source?: string;
  workflow_status?: string;
  sort?: string;
  page?: number;
  page_size?: number;
}

interface UpdateIssueInternalMetaRequest {
  workflow_status: "" | "todo" | "in_progress" | "done";
}

type ReplaceIssueChecklistRequest = { items: Schemas["IssueChecklistItemInput"][] };

/** 契约名为 CreateIssueRequest。 */
type CreateIssueRequest = Schemas["CreateIssueRequest"];

/** 契约名为 UpdateIssueRequest。 */
type UpdateInternalIssueRequest = Schemas["UpdateIssueRequest"];

interface BatchCloseDoneRequest {
  source?: "internal" | "github";
}

/** 服务端 30s 停发新的 GitHub PATCH，之后还要串行落库；60s 给落库留余量。 */
const BATCH_CLOSE_TIMEOUT_MS = 60_000;
// 只有拉取阶段有 30s 整批预算；前置读库与串行写回无上界（与其它端点
// 同口径）。120s 只约束客户端等待——超时返回后服务端写回可能仍继续，
// 数据照常落库（INT-175）。
const SYNC_PULL_REQUESTS_TIMEOUT_MS = 120_000;

/** 契约名为 IssueBatchResult。 */
export type BatchCloseDoneResponse = Schemas["IssueBatchResult"];

interface CreateInternalIssueCommentRequest {
  body: string;
}

/** 契约名为 IssueCommentDraft（INT-252）。 */
export type IssueCommentDraft = Schemas["IssueCommentDraft"];

/** 契约名为 UpsertShipHookRequest。 */
type UpsertShipHookRequest = Schemas["UpsertShipHookRequest"];

export type CollabDeleteSection = "all" | "consensus" | "summary";

export const issueApi = {
  create: (projectId: string, data: CreateIssueRequest) =>
    api.post(`projects/${projectId}/issues`, { json: data }).json<ApiResponse<Issue>>(),

  list: (projectId: string, params: IssueListParams = {}) =>
    api
      .get(`projects/${projectId}/issues`, {
        searchParams: {
          page: params.page ?? 1,
          page_size: params.page_size ?? 20,
          ...(params.state ? { state: params.state } : {}),
          ...(params.q ? { q: params.q } : {}),
          ...(params.label ? { label: params.label } : {}),
          ...(params.source ? { source: params.source } : {}),
          ...(params.workflow_status ? { workflow_status: params.workflow_status } : {}),
          ...(params.sort ? { sort: params.sort } : {}),
        },
      })
      .json<ApiResponse<PaginatedData<Issue>>>(),

  count: (projectId: string, params: IssueListParams = {}) =>
    api
      .get(`projects/${projectId}/issues/count`, {
        searchParams: {
          ...(params.state ? { state: params.state } : {}),
          ...(params.q ? { q: params.q } : {}),
          ...(params.label ? { label: params.label } : {}),
          ...(params.source ? { source: params.source } : {}),
          ...(params.workflow_status ? { workflow_status: params.workflow_status } : {}),
        },
      })
      .json<ApiResponse<{ count: number }>>(),

  batchCloseDone: (projectId: string, data: BatchCloseDoneRequest = {}) =>
    api
      .post(`projects/${projectId}/issues/batch-close`, {
        json: data,
        timeout: BATCH_CLOSE_TIMEOUT_MS,
      })
      .json<ApiResponse<BatchCloseDoneResponse>>(),

  filterOptions: (projectId: string) =>
    api
      .get(`projects/${projectId}/issues/filter-options`)
      .json<ApiResponse<IssueFilterOptions>>(),

  repoLabels: (projectId: string) =>
    api
      .get(`projects/${projectId}/issues/repo-labels`)
      .json<ApiResponse<IssueLabel[]>>(),

  get: (issueId: string) =>
    api.get(`issues/${issueId}`).json<ApiResponse<Issue>>(),

  update: (issueId: string, data: UpdateInternalIssueRequest) =>
    api.put(`issues/${issueId}`, { json: data }).json<ApiResponse<Issue>>(),

  uploadAsset: (issueId: string, formData: FormData) =>
    api.post(`issues/${issueId}/assets`, { body: formData }).json<ApiResponse<IssueAsset>>(),

  uploadDraftAsset: (projectId: string, formData: FormData) =>
    api.post(`projects/${projectId}/issues/assets`, { body: formData }).json<ApiResponse<IssueAsset>>(),

  comments: (issueId: string, page = 1, pageSize = 20) =>
    api
      .get(`issues/${issueId}/comments`, {
        searchParams: { page, page_size: pageSize },
      })
      .json<ApiResponse<PaginatedData<IssueComment>>>(),

  createComment: (issueId: string, data: CreateInternalIssueCommentRequest) =>
    api.post(`issues/${issueId}/comments`, { json: data }).json<ApiResponse<IssueComment>>(),

  /** 打开详情即算读过；仅 JWT 有效，GET 与 API Key 不会消未读 */
  markRead: (issueId: string) =>
    api.post(`issues/${issueId}/read`).json<ApiResponse<null>>(),

  timeline: (issueId: string, page = 1, pageSize = 20) =>
    api
      .get(`issues/${issueId}/timeline`, {
        searchParams: { page, page_size: pageSize },
      })
      .json<ApiResponse<PaginatedData<IssueTimelineEvent>>>(),

  sync: (projectId: string) =>
    api
      .post(`projects/${projectId}/issues/sync`)
      .json<ApiResponse<IssueSyncResult>>(),

  updateInternalMeta: (issueId: string, data: UpdateIssueInternalMetaRequest) =>
    api
      .put(`issues/${issueId}/internal-meta`, { json: data })
      .json<ApiResponse<IssueInternalMeta | null>>(),

  replaceChecklist: (issueId: string, data: ReplaceIssueChecklistRequest) =>
    api
      .put(`issues/${issueId}/checklist`, { json: data })
      .json<ApiResponse<IssueInternalMeta | null>>(),

  getCollab: (issueId: string) =>
    api.get(`issues/${issueId}/collab`).json<ApiResponse<IssueCollabArea>>(),

  deleteCollabSection: (issueId: string, section: CollabDeleteSection) => {
    const path =
      section === "all"
        ? `issues/${issueId}/collab`
        : `issues/${issueId}/collab/${section}`;
    return api.delete(path).json<ApiResponse<null>>();
  },

  upsertShipHook: (issueId: string, data: UpsertShipHookRequest) =>
    api
      .put(`issues/${issueId}/ship-hook`, { json: data })
      .json<ApiResponse<IssueShipHook>>(),

  deleteShipHook: (issueId: string) =>
    api.delete(`issues/${issueId}/ship-hook`).json<ApiResponse<null>>(),

  attachPullRequest: (issueId: string, url: string) =>
    api
      .post(`issues/${issueId}/pull-requests`, { json: { url } })
      .json<ApiResponse<IssuePullRequest>>(),

  syncPullRequests: (issueId: string) =>
    api
      .post(`issues/${issueId}/pull-requests/sync`, {
        timeout: SYNC_PULL_REQUESTS_TIMEOUT_MS,
      })
      .json<ApiResponse<IssuePullRequestSyncResult>>(),

  detachPullRequest: (issueId: string, linkId: string) =>
    api
      .delete(`issues/${issueId}/pull-requests/${linkId}`)
      .json<ApiResponse<null>>(),

  /** 待审的 GitHub 评论草稿（仅 JWT）；列表与打开页面都不会发送任何远端请求 */
  commentDrafts: (issueId: string) =>
    api
      .get(`issues/${issueId}/comment-drafts`)
      .json<ApiResponse<{ items: IssueCommentDraft[] }>>(),

  rejectCommentDraft: (issueId: string, draftId: string) =>
    api
      .post(`issues/${issueId}/comment-drafts/${draftId}/reject`)
      .json<ApiResponse<IssueCommentDraft>>(),

  publishCommentDraft: (issueId: string, draftId: string) =>
    api
      .post(`issues/${issueId}/comment-drafts/${draftId}/publish`)
      .json<ApiResponse<IssueCommentDraft>>(),

  archiveCommentDraft: (issueId: string, draftId: string) =>
    api
      .post(`issues/${issueId}/comment-drafts/${draftId}/archive`)
      .json<ApiResponse<IssueCommentDraft>>(),
};
