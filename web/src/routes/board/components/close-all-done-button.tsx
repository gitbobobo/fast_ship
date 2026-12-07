import { useState } from "react";
import { XCircle } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  BatchCloseDialog,
  type BatchCloseInitialItem,
} from "@/components/issues/batch-close-dialog";
import { useOpenDoneIssueIds } from "@/lib/hooks/use-issues";

/**
 * 看板「已完成」列的「关闭全部」：点按钮即开弹窗，取本项目 open+done 的
 * issue ID（最多 201 条用于超限判定）交给 BatchCloseDialog 跳过粘贴步、
 * 直接 dry_run 预览，原因默认 completed、默认全勾选（INT-246）。
 *
 * 名单必须等本次请求回来才交给弹窗：关闭语义是「任何 open 都能关」，拿缓存里
 * 的旧名单会把已被拖出「已完成」的问题一起关掉。
 */
export function CloseAllDoneButton({ projectId }: { projectId: string }) {
  const [open, setOpen] = useState(false);
  // 每次打开都换一个名单查询键：拿不到「这一次」的名单就不进预览，缓存里的旧
  // 名单一律不用（把已拖出「已完成」但仍 open 的问题关掉是不可撤回的）。
  const [openEpoch, setOpenEpoch] = useState(0);
  const issueIds = useOpenDoneIssueIds(projectId, open, openEpoch);

  const listReady = !issueIds.isFetching && issueIds.data !== undefined;
  const initialItems: BatchCloseInitialItem[] | undefined = listReady
    ? issueIds.data!.map((issueId) => ({
        issueId,
        stateReason: "completed" as const,
      }))
    : undefined;

  return (
    <>
      <Button
        variant="outline"
        size="sm"
        className="h-7 text-xs"
        onClick={() => {
          setOpenEpoch((epoch) => epoch + 1);
          setOpen(true);
        }}
      >
        <XCircle className="mr-1 h-3 w-3" />
        关闭全部
      </Button>
      <BatchCloseDialog
        open={open}
        onOpenChange={setOpen}
        initialItems={initialItems}
        initialPending={open && !listReady && !issueIds.isError}
        initialError={issueIds.isError ? "获取「已完成」问题失败，请重试" : undefined}
        onRetryInitial={() => void issueIds.refetch()}
      />
    </>
  );
}
