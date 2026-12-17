import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { issueApi, type IssueCommentDraft } from "@/lib/api/issues";

// 待审的 GitHub 评论草稿（INT-252）：MCP 只能提请，这里只给项目所有者读与
// 逐条确认。所有动作之后都要刷新草稿卡片与评论列表——发布成功会多一条评论。
export const commentDraftsKey = (issueId: string) =>
  ["issues", issueId, "comment-drafts"] as const;

export function useIssueCommentDrafts(issueId: string) {
  return useQuery({
    queryKey: commentDraftsKey(issueId),
    queryFn: async () => {
      const res = await issueApi.commentDrafts(issueId);
      return res.data.items;
    },
    enabled: !!issueId,
  });
}

function useDraftAction(
  issueId: string,
  action: (issueId: string, draftId: string) => Promise<{ data?: IssueCommentDraft }>,
) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (draftId: string) => action(issueId, draftId),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: commentDraftsKey(issueId) });
      queryClient.invalidateQueries({ queryKey: ["issues", issueId, "comments"] });
      queryClient.invalidateQueries({ queryKey: ["issues", issueId] });
    },
  });
}

export function useRejectCommentDraft(issueId: string) {
  return useDraftAction(issueId, issueApi.rejectCommentDraft);
}

export function usePublishCommentDraft(issueId: string) {
  return useDraftAction(issueId, issueApi.publishCommentDraft);
}

export function useArchiveCommentDraft(issueId: string) {
  return useDraftAction(issueId, issueApi.archiveCommentDraft);
}
