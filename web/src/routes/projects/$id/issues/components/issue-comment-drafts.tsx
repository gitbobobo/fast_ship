import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import {
  AlertTriangle,
  CheckCircle2,
  Clock,
  ExternalLink,
  Loader2,
  ShieldQuestion,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { GitHubContent } from "@/components/github-content";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import {
  commentDraftsKey,
  useArchiveCommentDraft,
  useIssueCommentDrafts,
  usePublishCommentDraft,
  useRejectCommentDraft,
} from "@/lib/hooks/use-issue-comment-drafts";
import { type IssueCommentDraft } from "@/lib/api/issues";
import { errorText } from "@/lib/api/client";
import { cn } from "@/lib/utils";
import { formatDate, formatRelativeTime } from "@/lib/utils/format";

// MCP 对 GitHub 来源 Issue 只能提请发评论（INT-252）：这里给项目所有者逐条
// 确认。界面刻意不提供批量批准、不自动提交、不自动重试——每条都要人看过。
//
// 剩余时间只用于展示「还有多久过期」；是否过期由服务端的 expires_at 判定，
// 客户端不据此放行任何操作。

const STATUS_LABEL: Record<IssueCommentDraft["status"], string> = {
  pending: "待确认",
  sending: "发送中",
  published: "已发布",
  failed: "发送失败",
  unknown: "结果不明",
  rejected: "已拒绝",
  archived: "已归档",
  invalidated: "已失效",
};

/**
 * 可批准（仍能确认发布或拒绝）的草稿。过期 pending 与 sending 都没有可点的
 * 确认/拒绝按钮，不计入发布确认数。
 */
function isConfirmable(draft: IssueCommentDraft) {
  return draft.status === "pending" && !draft.expired;
}

/** 结果不明、需要先到 GitHub 核对再归档的草稿。 */
function isNeedsReview(draft: IssueCommentDraft) {
  return draft.status === "unknown";
}

function formatRemaining(seconds: number) {
  if (seconds <= 0) return "已过期";
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  if (hours > 0) return `${hours} 小时 ${minutes} 分`;
  if (minutes > 0) return `${minutes} 分钟`;
  return `${seconds} 秒`;
}

interface IssueCommentDraftsProps {
  issueId: string;
  /** `?commentDraft=` 深链目标；命中时自动展开该卡片 */
  focusDraftId?: string | null;
}

/**
 * 「待确认的 GitHub 评论」区：MCP 提请的草稿在这里逐条人工确认。
 * 没有草稿时整块不渲染，避免在正常发评论的路径上多一块空卡片。
 */
export function IssueCommentDrafts({ issueId, focusDraftId }: IssueCommentDraftsProps) {
  const { data: drafts, isLoading } = useIssueCommentDrafts(issueId);
  const rejectDraft = useRejectCommentDraft(issueId);
  const publishDraft = usePublishCommentDraft(issueId);
  const archiveDraft = useArchiveCommentDraft(issueId);
  const [confirmDraft, setConfirmDraft] = useState<IssueCommentDraft | null>(null);
  const [publishNeedsReview, setPublishNeedsReview] = useState(false);
  const queryClient = useQueryClient();
  const [expandedId, setExpandedId] = useState<string | null>(focusDraftId ?? null);
  const cardRefs = useRef<Record<string, HTMLDivElement | null>>({});

  useEffect(() => {
    if (!focusDraftId) return;
    setExpandedId(focusDraftId);
    const node = cardRefs.current[focusDraftId];
    if (node) {
      node.scrollIntoView({ block: "center" });
    }
  }, [focusDraftId, drafts]);

  if (isLoading) {
    return <Skeleton className="mb-6 h-32 rounded-2xl" />;
  }
  if (!drafts || drafts.length === 0) {
    return null;
  }

  const confirmableCount = drafts.filter(isConfirmable).length;
  const reviewCount = drafts.filter(isNeedsReview).length;
  const heading =
    confirmableCount > 0
      ? "待确认的 GitHub 评论"
      : reviewCount > 0
        ? "待核对的 GitHub 评论"
        : "GitHub 评论记录";
  const badgeCount = confirmableCount > 0 ? confirmableCount : reviewCount;
  const description =
    confirmableCount === 0 && reviewCount > 0
      ? "Agent 通过 MCP 只能提请，不会直接发到 GitHub；这些评论发送结果未确认，请先到 GitHub 核对，再点「已核对，归档」；确认未发出的，归档后可重新提请。"
      : "Agent 通过 MCP 只能提请，不会直接发到 GitHub；每条都要你确认后才会发布一次。";

  const handleReject = async (draft: IssueCommentDraft) => {
    try {
      await rejectDraft.mutateAsync(draft.id);
      toast.success("已拒绝这条评论，不会发送到 GitHub");
    } catch (err) {
      toast.error(errorText(err, "拒绝失败，请刷新后重试"));
    }
  };

  const handleArchive = async (draft: IssueCommentDraft) => {
    try {
      await archiveDraft.mutateAsync(draft.id);
      toast.success("已归档");
    } catch (err) {
      toast.error(errorText(err, "归档失败，请刷新后重试"));
    }
  };

  const handlePublish = async (draft: IssueCommentDraft) => {
    try {
      const res = await publishDraft.mutateAsync(draft.id);
      setConfirmDraft(null);
      setPublishNeedsReview(false);
      const result = res.data;
      if (result?.mirror_pending) {
        toast.success("已发布，等待同步");
      } else {
        toast.success("已发布到 GitHub");
      }
    } catch (err) {
      // 请求失败时结果可能不确定（评论或许已发出）：弹窗保持打开并切到待核对态，
      // 不把「确认发布」继续摆在主操作位上，避免用户立刻重复提交。
      setPublishNeedsReview(true);
      toast.error(errorText(err, "发布失败，请到 GitHub 核对后再处理"));
    }
  };

  const handleRefreshDraftsAfterFailure = () => {
    setConfirmDraft(null);
    setPublishNeedsReview(false);
    void queryClient.invalidateQueries({ queryKey: commentDraftsKey(issueId) });
  };

  return (
    <Card className="mb-6 border-amber-500/30 bg-amber-500/[0.03]">
      <CardContent className="space-y-4 p-5 md:p-6">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h2 className="flex items-center gap-2 text-sm font-semibold">
              <ShieldQuestion className="h-4 w-4 text-amber-600 dark:text-amber-400" />
              {heading}
              {badgeCount > 0 ? (
                <Badge variant="secondary">{badgeCount}</Badge>
              ) : null}
            </h2>
            <p className="mt-1 text-sm text-muted-foreground">{description}</p>
          </div>
        </div>

        <div className="space-y-3">
          {drafts.map((draft) => {
            const expanded = expandedId === draft.id;
            const isExpiredPending = draft.status === "pending" && draft.expired;
            const isRejecting =
              rejectDraft.isPending && rejectDraft.variables === draft.id;
            const isArchiving =
              archiveDraft.isPending && archiveDraft.variables === draft.id;
            return (
              <div
                key={draft.id}
                ref={(node) => {
                  cardRefs.current[draft.id] = node;
                }}
                className={cn(
                  "rounded-xl border bg-card/80 p-4",
                  focusDraftId === draft.id && "ring-2 ring-amber-500/40",
                )}
              >
                <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                  <Badge variant={draft.status === "pending" && !isExpiredPending ? "default" : "secondary"}>
                    {isExpiredPending ? "已过期" : STATUS_LABEL[draft.status]}
                  </Badge>
                  {draft.issue_url ? (
                    <a
                      href={draft.issue_url}
                      target="_blank"
                      rel="noreferrer"
                      className="inline-flex items-center gap-1 font-medium text-foreground hover:underline"
                    >
                      {draft.repo_owner}/{draft.repo_name}#{draft.issue_number}
                      <ExternalLink className="h-3 w-3" />
                    </a>
                  ) : (
                    <span>
                      {draft.repo_owner}/{draft.repo_name}#{draft.issue_number}
                    </span>
                  )}
                  <span>·</span>
                  <span>以 @{draft.actor_login} 身份发布</span>
                  {draft.status === "pending" && !isExpiredPending ? (
                    <>
                      <span>·</span>
                      <span className="inline-flex items-center gap-1">
                        <Clock className="h-3 w-3" />
                        {formatRemaining(draft.remaining_seconds)}
                      </span>
                    </>
                  ) : null}
                  <span>·</span>
                  <span>提请于 {formatRelativeTime(draft.created_at)}</span>
                </div>

                {isExpiredPending ? (
                  <p className="mt-2 flex items-center gap-1 text-xs text-destructive">
                    <AlertTriangle className="h-3.5 w-3.5" />
                    这条草稿已过期，不能再发布；需要发送请重新提请。
                  </p>
                ) : null}

                {draft.status === "unknown" ? (
                  <p className="mt-2 flex items-start gap-1 text-xs text-amber-700 dark:text-amber-300">
                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                    请先到 GitHub 核对，再点「已核对，归档」。归档不会重发；若确认未发出，归档后可重新提请。
                  </p>
                ) : null}

                <div className="mt-3 space-y-2">
                  <button
                    type="button"
                    className="text-xs font-medium text-muted-foreground hover:text-foreground"
                    onClick={() => setExpandedId(expanded ? null : draft.id)}
                  >
                    {expanded ? "收起内容" : "查看完整原文"}
                  </button>
                  {expanded ? <DraftBody body={draft.body} /> : null}
                </div>

                <div className="mt-3 flex flex-wrap items-center gap-2">
                  {draft.status === "pending" && !draft.expired ? (
                    <>
                      <Button
                        size="sm"
                        onClick={() => {
                          setPublishNeedsReview(false);
                          setConfirmDraft(draft);
                        }}
                        disabled={isRejecting}
                      >
                        发布到 GitHub
                      </Button>
                      <Button
                        size="sm"
                        variant="outline"
                        onClick={() => void handleReject(draft)}
                        disabled={isRejecting}
                      >
                        {isRejecting ? <Loader2 className="mr-1 h-3.5 w-3.5 animate-spin" /> : null}
                        拒绝
                      </Button>
                    </>
                  ) : null}
                  {draft.status === "unknown" ? (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => void handleArchive(draft)}
                      disabled={isArchiving}
                    >
                      {isArchiving ? <Loader2 className="mr-1 h-3.5 w-3.5 animate-spin" /> : null}
                      已核对，归档
                    </Button>
                  ) : null}
                  {draft.status === "published" ? (
                    <span className="flex flex-wrap items-center gap-2 text-xs text-emerald-600 dark:text-emerald-400">
                      <CheckCircle2 className="h-3.5 w-3.5" />
                      {draft.mirror_pending ? "已发布，等待同步" : "已发布"}
                      {draft.handled_at ? ` · ${formatDate(draft.handled_at)}` : ""}
                      {draft.remote_comment_url ? (
                        <a
                          href={draft.remote_comment_url}
                          target="_blank"
                          rel="noreferrer"
                          className="inline-flex items-center gap-1 hover:underline"
                        >
                          查看远端评论
                          <ExternalLink className="h-3 w-3" />
                        </a>
                      ) : null}
                    </span>
                  ) : null}
                  {draft.status === "rejected" || draft.status === "invalidated" || draft.status === "failed" ? (
                    <span className="flex items-center gap-1 text-xs text-muted-foreground">
                      <X className="h-3.5 w-3.5" />
                      {draft.status === "failed"
                        ? "GitHub 拒绝了这次写入；需要发送请重新提请"
                        : "不会发送到 GitHub"}
                      {draft.handled_at ? ` · ${formatDate(draft.handled_at)}` : ""}
                    </span>
                  ) : null}
                </div>
              </div>
            );
          })}
        </div>
      </CardContent>

      <PublishConfirmDialog
        draft={confirmDraft}
        isPublishing={publishDraft.isPending}
        needsReview={publishNeedsReview}
        onCancel={() => {
          setConfirmDraft(null);
          setPublishNeedsReview(false);
        }}
        onRefresh={handleRefreshDraftsAfterFailure}
        onConfirm={(draft) => void handlePublish(draft)}
      />
    </Card>
  );
}

/** 草稿原文：默认只读原文（保留隐藏注释、不加载外部资源），可切到安全预览。 */
function DraftBody({ body }: { body: string }) {
  const [preview, setPreview] = useState(false);
  return (
    <div className="space-y-2">
      <button
        type="button"
        className="text-xs font-medium text-muted-foreground hover:text-foreground"
        onClick={() => setPreview((v) => !v)}
      >
        {preview ? "查看原文" : "安全预览"}
      </button>
      {preview ? (
        <div className="markdown-body rounded-lg border bg-muted/30 p-3 text-sm">
          <GitHubContent markdown={body} />
        </div>
      ) : (
        <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border bg-muted/30 p-3 text-xs">
          {body}
        </pre>
      )}
    </div>
  );
}

/**
 * 发布二次确认：再次显示目标、身份与完整原文，警示会以该身份对外发布。
 * 默认焦点在取消，只有点「确认发布到 GitHub」才真正提交。
 */
function PublishConfirmDialog({
  draft,
  isPublishing,
  needsReview,
  onCancel,
  onConfirm,
  onRefresh,
}: {
  draft: IssueCommentDraft | null;
  isPublishing: boolean;
  needsReview: boolean;
  onCancel: () => void;
  onConfirm: (draft: IssueCommentDraft) => void;
  onRefresh: () => void;
}) {
  return (
    <Dialog open={!!draft} onOpenChange={(open) => (open ? undefined : onCancel())}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{needsReview ? "发布结果待核对" : "确认发布到 GitHub？"}</DialogTitle>
          <DialogDescription>
            {needsReview ? (
              "请求失败，这条评论可能已经发出。请先到 GitHub 核对是否已存在，再刷新草稿状态查看最新结果；确认未发出后再重新提请。"
            ) : (
              <>
                这条评论会立即以 @{draft?.actor_login} 的身份公开发布到{" "}
                {draft ? `${draft.repo_owner}/${draft.repo_name}#${draft.issue_number}` : ""}
                ，发布后无法撤回。请确认这是你要对外说的话。
              </>
            )}
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          {needsReview ? (
            <div className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/[0.06] p-3 text-xs text-amber-800 dark:text-amber-300">
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>
                发布结果待核对：请求失败，评论可能已经发出。请先到 GitHub 核对，再刷新草稿状态查看最新结果。
              </span>
            </div>
          ) : null}
          {draft?.issue_url ? (
            <a
              href={draft.issue_url}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 text-sm text-muted-foreground hover:underline"
            >
              目标：{draft.repo_owner}/{draft.repo_name}#{draft.issue_number}
              <ExternalLink className="h-3 w-3" />
            </a>
          ) : null}
          <div className="rounded-lg border bg-muted/30 p-3">
            <p className="mb-2 text-xs font-medium text-muted-foreground">
              {needsReview ? "本次提交的完整原文" : "将对外发布的完整原文"}
            </p>
            <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words text-xs">
              {draft?.body}
            </pre>
          </div>
        </div>
        <DialogFooter>
          {needsReview ? (
            <>
              <Button variant="outline" onClick={onRefresh}>
                刷新状态
              </Button>
              {draft?.issue_url ? (
                <Button
                  render={
                    <a href={draft.issue_url} target="_blank" rel="noreferrer" />
                  }
                >
                  到 GitHub 核对
                  <ExternalLink className="h-3 w-3" />
                </Button>
              ) : null}
            </>
          ) : (
            <>
              {/* 默认焦点在取消：误按回车不应该把评论发出去。 */}
              <DialogClose render={<Button variant="outline" autoFocus />}>
                取消
              </DialogClose>
              <Button
                onClick={() => draft && onConfirm(draft)}
                disabled={isPublishing}
              >
                {isPublishing ? <Loader2 className="mr-1 h-4 w-4 animate-spin" /> : null}
                确认发布到 GitHub
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
