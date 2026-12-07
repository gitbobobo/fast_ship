import { useEffect, useRef, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  Loader2,
  RotateCcw,
} from "lucide-react";
import { HTTPError } from "ky";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { OptionSelect } from "@/components/ui/option-select";
import { Textarea } from "@/components/ui/textarea";
import {
  parseBatchCloseList,
  selectSubmitableEntries,
  type ParsedCloseEntry,
} from "@/lib/batch-close-list";
import {
  type BatchCloseResult,
  type BatchCloseStateReason,
} from "@/lib/api/issues";
import {
  useBatchCloseDryRun,
  useBatchCloseIssues,
} from "@/lib/hooks/use-issues";
import { cn } from "@/lib/utils";

const BATCH_CLOSE_MAX = 200;

const REASON_OPTIONS = [
  { value: "completed", label: "已完成" },
  { value: "not_planned", label: "不计划做" },
] as const;

// 整请求层「结果未确认」的统一文案：远端可能已生效（部分关闭已落地），
// 误报失败的代价高于多提示一次刷新（INT-185）。
const REQUEST_UNCONFIRMED_COPY = "请求超时：部分问题可能已关闭，请刷新确认结果";

export interface BatchCloseInitialItem {
  issueId: string;
  stateReason: BatchCloseStateReason;
}

type RowStatus =
  | "ready"
  | "invalid"
  | "closed"
  | "failed"
  | "unparsable"
  | "duplicate";

interface PreviewRow {
  key: string;
  /** 本地清单行号（1 起）；看板入口无原文本时不带 */
  lineNumber?: number;
  /** 原文（仅解析不出的行展示） */
  raw?: string;
  issueId?: string;
  stateReason: BatchCloseStateReason;
  reference?: string;
  title?: string;
  projectName?: string;
  workflowStatus?: string;
  status: RowStatus;
  /** 无效/失败原因，就地展示 */
  note?: string;
  checked: boolean;
}

/**
 * 批量关闭两步弹窗（INT-246），「粘贴关闭」与看板「关闭全部」共用：
 * 步骤一粘贴代理输出的关闭清单，步骤二 dry_run 预览逐条确认后提交。
 * 提交后弹窗不关——失败行保留勾选可直接重试；可关行全部落地才自动关闭。
 * 调用方传 initialItems（看板入口）时跳过粘贴步直接预览。
 */
export function BatchCloseDialog({
  open,
  onOpenChange,
  initialItems,
  initialPending = false,
  initialError,
  onRetryInitial,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** 调用方直接给条目（如看板入口取到的 ID），跳过粘贴步进预览 */
  initialItems?: BatchCloseInitialItem[];
  /** initialItems 还在加载（弹窗先开、数据后到），显示加载态等待 */
  initialPending?: boolean;
  /** 调用方取名单失败：弹窗展示错误并允许重试（重试走 onRetryInitial） */
  initialError?: string;
  onRetryInitial?: () => void;
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        {open && (
          <BatchCloseDialogBody
            initialItems={initialItems}
            initialPending={initialPending}
            initialError={initialError}
            onRetryInitial={onRetryInitial}
            onClose={() => onOpenChange(false)}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

function BatchCloseDialogBody({
  initialItems,
  initialPending,
  initialError,
  onRetryInitial,
  onClose,
}: {
  initialItems?: BatchCloseInitialItem[];
  initialPending: boolean;
  initialError?: string;
  onRetryInitial?: () => void;
  onClose: () => void;
}) {
  // direct=调用方给条目直接预览；paste=用户粘贴清单
  const [mode, setMode] = useState<"direct" | "paste">(() =>
    initialItems || initialPending || initialError ? "direct" : "paste",
  );
  const [rows, setRows] = useState<PreviewRow[] | null>(null);
  const [text, setText] = useState("");
  const [parseError, setParseError] = useState<string | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [submitNotice, setSubmitNotice] = useState<string | null>(null);

  const dryRun = useBatchCloseDryRun();
  const closeBatch = useBatchCloseIssues();
  const importedRef = useRef(false);

  const entryToRow = (entry: ParsedCloseEntry): PreviewRow => ({
    key: `line-${entry.lineNumber}`,
    lineNumber: entry.lineNumber,
    raw: entry.raw,
    issueId: entry.issueId,
    stateReason: entry.stateReason ?? "completed",
    status: entry.duplicate
      ? "duplicate"
      : entry.valid
        ? "ready"
        : "unparsable",
    note: entry.note,
    checked: entry.valid,
  });

  // dry_run 结论合并回本地行：invalid 置灰，ready 行补齐项目名/标题等远端信息
  const mergeRows = (
    baseRows: PreviewRow[],
    result: BatchCloseResult,
  ): PreviewRow[] => {
    const byId = new Map(result.items.map((item) => [item.issue_id, item]));
    return baseRows.map((row) => {
      if (!row.issueId || !row.checked) return row;
      const remote = byId.get(row.issueId);
      if (!remote) return row;
      const info = {
        reference: remote.reference,
        title: remote.title,
        projectName: remote.project_name,
        workflowStatus: remote.workflow_status,
      };
      if (remote.status === "invalid") {
        return {
          ...row,
          ...info,
          status: "invalid" as const,
          checked: false,
          note: remote.error ?? "无法关闭",
        };
      }
      return { ...row, ...info };
    });
  };

  const importEntries = async (
    entries: ParsedCloseEntry[],
    fromPaste: boolean,
  ) => {
    const submitable = selectSubmitableEntries(entries);
    if (submitable.length > BATCH_CLOSE_MAX || submitable.length === 0) {
      // 超限不发请求（后端去重后 >200 整批 41201）；全部行都解析不出时空 items
      // 会被后端判 400。两种都直接进预览：逐条展示无效行/超限提示，不卡在粘贴步。
      setLoadError(null);
      setRows(entries.map(entryToRow));
      return;
    }
    try {
      const result = await dryRun.mutateAsync(
        submitable.map((entry) => ({
          issue_id: entry.issueId!,
          state_reason: entry.stateReason!,
        })),
      );
      setLoadError(null);
      setRows(mergeRows(entries.map(entryToRow), result));
    } catch (error) {
      const message = await formatPrefetchError(error);
      if (fromPaste) {
        // dry_run 只读不写库：留在粘贴步可原样重试
        toast.error(message);
      } else {
        setLoadError(message);
      }
    }
  };

  const initialEntries = (): ParsedCloseEntry[] =>
    (initialItems ?? []).map((item, index) => ({
      lineNumber: index + 1,
      raw: item.issueId,
      issueId: item.issueId,
      stateReason: item.stateReason,
      valid: true,
    }));

  // direct 模式：名单到位后导入一次；用户「重新粘贴」后不再触发。名单本身取失败
  // （initialError）时保持错误态，等调用方重取后由本 effect 接手。
  useEffect(() => {
    if (mode !== "direct" || importedRef.current || initialPending) return;
    if (!initialItems) return;
    importedRef.current = true;
    void importEntries(initialEntries(), false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mode, initialItems, initialPending]);

  // 「重试」必须真的重发：名单已就绪时重跑 dry_run，名单本身失败时请调用方重取。
  const retryInitial = () => {
    setLoadError(null);
    if (initialItems) {
      void importEntries(initialEntries(), false);
      return;
    }
    onRetryInitial?.();
  };

  const handleParse = () => {
    setParseError(null);
    const parsed = parseBatchCloseList(text);
    if (parsed.error) {
      setParseError(parsed.error);
      return;
    }
    if (parsed.entries.length === 0) {
      setParseError("清单里没有条目");
      return;
    }
    void importEntries(parsed.entries, true);
  };

  const backToPaste = () => {
    setMode("paste");
    setRows(null);
    setSubmitNotice(null);
  };

  // 失败行保留勾选可重试，与 ready 行一样计入可提交集合
  const submitableRows =
    rows?.filter(
      (row) =>
        row.checked && (row.status === "ready" || row.status === "failed"),
    ) ?? [];
  const selectedCount = submitableRows.length;
  // 超限态由当前勾选推导（不是粘滞标志）：用户取消勾选降到 200 条以内就应该能提交。
  const overLimit = selectedCount > BATCH_CLOSE_MAX;

  const handleSubmit = async () => {
    if (!rows || selectedCount === 0) return;
    setSubmitNotice(null);
    const payload = submitableRows.map((row) => ({
      issue_id: row.issueId!,
      state_reason: row.stateReason,
    }));
    let result: BatchCloseResult;
    try {
      result = await closeBatch.mutateAsync(payload);
    } catch (error) {
      // 请求层超时/网络错误：结果未确认，不把行标失败，保留勾选可重试
      setSubmitNotice(await formatBatchCloseError(error));
      return;
    }
    const byId = new Map(result.items.map((item) => [item.issue_id, item]));
    const nextRows = rows.map((row) => {
      if (
        !row.checked ||
        (row.status !== "ready" && row.status !== "failed") ||
        !row.issueId
      )
        return row;
      const remote = byId.get(row.issueId);
      if (!remote) return row;
      if (remote.status === "closed") {
        return { ...row, status: "closed" as const, checked: false, note: undefined };
      }
      if (remote.status === "invalid") {
        return {
          ...row,
          status: "invalid" as const,
          checked: false,
          note: remote.error ?? "无法关闭",
        };
      }
      // failed：保留勾选与原因，可直接再次提交重试
      return { ...row, status: "failed" as const, note: remote.error ?? "关闭失败" };
    });
    setRows(nextRows);
    // 只有本轮提交的每一条都真的 closed 才算全成功：全被并发关掉（invalid）时
    // 弹「已关闭 0 个问题」并关窗会让用户看不到逐条结论。
    if (result.closed === payload.length) {
      toast.success(`已关闭 ${result.closed} 个问题`);
      onClose();
    }
  };

  if (mode === "direct" && !rows) {
    const errorText = loadError ?? initialError;
    return (
      <div className="flex flex-col items-center gap-3 py-8">
        {errorText ? (
          <>
            <p className="text-sm text-destructive">{errorText}</p>
            <Button variant="outline" size="sm" onClick={retryInitial}>
              <RotateCcw className="mr-1.5 h-3.5 w-3.5" />
              重试
            </Button>
          </>
        ) : (
          <>
            <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
            <p className="text-sm text-muted-foreground">
              正在获取可关闭的问题…
            </p>
          </>
        )}
      </div>
    );
  }

  if (!rows) {
    return (
      <>
        <DialogHeader>
          <DialogTitle>粘贴关闭清单</DialogTitle>
          <DialogDescription>
            粘贴代理输出的关闭清单（fast-ship-close v1
            格式），解析后逐条确认再关闭。
          </DialogDescription>
        </DialogHeader>
        <Textarea
          value={text}
          onChange={(event) => setText(event.target.value)}
          placeholder={"fast-ship-close v1\n<issue_id> completed   # INT-12 已完成的说明"}
          className="min-h-40 font-mono text-xs"
        />
        {parseError && <p className="text-xs text-destructive">{parseError}</p>}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button onClick={handleParse} disabled={!text.trim() || dryRun.isPending}>
            {dryRun.isPending ? "解析中…" : "解析"}
          </Button>
        </DialogFooter>
      </>
    );
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle>确认关闭问题</DialogTitle>
        <DialogDescription>
          逐条核对后提交；无效行不会阻塞其余行，失败行可勾选重试。
        </DialogDescription>
      </DialogHeader>
      {overLimit && (
        <p className="flex items-center gap-1.5 text-xs text-destructive">
          <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
          超过 {BATCH_CLOSE_MAX} 条，请分批粘贴，或取消部分勾选
        </p>
      )}
      {submitNotice && (
        <p className="rounded-md bg-amber-500/10 px-2 py-1.5 text-xs text-amber-700 dark:text-amber-400">
          {submitNotice}
        </p>
      )}
      <div className="-mx-1 max-h-[360px] space-y-1 overflow-y-auto px-1">
        {rows.length === 0 && (
          <p className="py-6 text-center text-sm text-muted-foreground">
            没有可关闭的问题
          </p>
        )}
        {rows.map((row) => (
          <BatchCloseRow
            key={row.key}
            row={row}
            disabled={closeBatch.isPending}
            onToggle={(checked) =>
              setRows((prev) =>
                prev!.map((item) =>
                  item.key === row.key ? { ...item, checked } : item,
                ),
              )
            }
            onReasonChange={(reason) =>
              setRows((prev) =>
                prev!.map((item) =>
                  item.key === row.key ? { ...item, stateReason: reason } : item,
                ),
              )
            }
          />
        ))}
      </div>
      <DialogFooter className="items-center sm:justify-between">
        <span className="text-xs text-muted-foreground">
          将关闭 {selectedCount} 条
        </span>
        <div className="flex gap-2">
          {!closeBatch.isPending && (
            <Button variant="ghost" onClick={backToPaste}>
              {mode === "direct" ? "重新粘贴" : "返回编辑"}
            </Button>
          )}
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button
            onClick={() => void handleSubmit()}
            disabled={closeBatch.isPending || overLimit || selectedCount === 0}
          >
            {closeBatch.isPending ? "关闭中…" : "关闭所选"}
          </Button>
        </div>
      </DialogFooter>
    </>
  );
}

function BatchCloseRow({
  row,
  disabled = false,
  onToggle,
  onReasonChange,
}: {
  row: PreviewRow;
  /** 提交在途时锁住本轮预览，避免旧响应覆盖用户在等待期间改的勾选/原因 */
  disabled?: boolean;
  onToggle: (checked: boolean) => void;
  onReasonChange: (reason: BatchCloseStateReason) => void;
}) {
  // 失败行保持可勾选以便重试；其余非 ready 行置灰
  const canToggle = row.status === "ready" || row.status === "failed";
  const rowLabel = row.reference ?? row.issueId ?? `第 ${row.lineNumber} 行`;
  // 未设置 workflow_status（含后端未返回该字段）同样不是 done，一律加「未完成」
  // 提示标记（INT-246）。
  const showUnfinished = canToggle && row.workflowStatus !== "done";

  return (
    <div
      className={cn(
        "flex items-center gap-2 rounded-md border px-2 py-1.5",
        !canToggle && "opacity-60",
        row.status === "closed" && "border-emerald-500/30 bg-emerald-500/5",
      )}
    >
      <Checkbox
        checked={row.checked}
        disabled={!canToggle || disabled}
        onCheckedChange={(checked) => onToggle(checked === true)}
        aria-label={`关闭 ${rowLabel}`}
        className={cn(!canToggle && "cursor-not-allowed opacity-40")}
      />
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-1.5">
          {row.projectName && (
            <span className="shrink-0 text-xs text-muted-foreground">
              {row.projectName}
            </span>
          )}
          {row.reference && (
            <span className="shrink-0 font-mono text-xs">{row.reference}</span>
          )}
          <span className="truncate text-sm">
            {row.title ?? row.raw ?? row.issueId}
          </span>
          {showUnfinished && (
            <span className="shrink-0 rounded-4xl border border-amber-500/40 px-2 py-0.5 text-xs text-amber-600 dark:text-amber-400">
              未完成
            </span>
          )}
        </div>
        {row.note && (
          <p className="mt-0.5 text-xs text-destructive">
            {row.lineNumber !== undefined && row.status === "unparsable"
              ? `第 ${row.lineNumber} 行：${row.note}`
              : row.note}
          </p>
        )}
      </div>
      {canToggle && (
        <div className="flex shrink-0 items-center gap-1">
          {/* 左侧是问题现状（未完成），右侧是本次要写入的理由；加前缀避免两句读起来互相否定 */}
          <span className="text-xs text-muted-foreground">关闭理由</span>
          <OptionSelect
            value={row.stateReason}
            disabled={disabled}
            onValueChange={(value) => {
              if (value === "completed" || value === "not_planned") {
                onReasonChange(value);
              }
            }}
            options={REASON_OPTIONS}
            aria-label={`关闭原因 ${rowLabel}`}
            className="h-7 w-24 shrink-0 text-xs"
            size="sm"
          />
        </div>
      )}
      {row.status === "closed" && (
        <span className="flex shrink-0 items-center gap-1 text-xs text-emerald-600 dark:text-emerald-400">
          <CheckCircle2 className="h-3.5 w-3.5" />
          已关闭
        </span>
      )}
      {row.status === "failed" && (
        <span className="shrink-0 text-xs text-destructive">失败</span>
      )}
    </div>
  );
}

/**
 * 提交请求层的错误映射：5xx / TypeError / SyntaxError / TimeoutError 都
 * 可能已在服务端关掉一部分，一律按「结果未确认，请刷新确认」处理，不把
 * 行标成失败（INT-185 的既有分支，随旧组件迁入）。
 */
export async function formatBatchCloseError(error: unknown): Promise<string> {
  if (error instanceof HTTPError) {
    const status = error.response.status;
    // 任何 5xx（含服务端自身 500 带 JSON 正文、网关 502/503/504）都可能已
    // 在服务端关掉一部分：一律提示刷新确认（INT-185 R9）。
    if (status >= 500) {
      const body = await error.response
        .json<ApiResponse<unknown>>()
        .catch(() => null);
      return body?.message
        ? `${REQUEST_UNCONFIRMED_COPY}（${body.message}）`
        : REQUEST_UNCONFIRMED_COPY;
    }
    const body = await error.response
      .json<ApiResponse<unknown>>()
      .catch(() => null);
    if (body?.message) return body.message;
  }
  // fetch 网络中断抛 TypeError：请求是否到达服务端未知，同样按刷新确认。
  if (error instanceof TypeError) {
    return REQUEST_UNCONFIRMED_COPY;
  }
  // 2xx 响应体截断/非 JSON 时 ky 的 .json() 抛 SyntaxError：请求已到达
  // 服务端、关闭可能已生效（INT-185 R4）。
  if (error instanceof SyntaxError) {
    return REQUEST_UNCONFIRMED_COPY;
  }
  // ky 超时（TimeoutError，非 HTTPError）：整批请求中断（INT-185）。
  if (error instanceof Error && error.name === "TimeoutError") {
    return REQUEST_UNCONFIRMED_COPY;
  }
  return "批量关闭失败";
}

/** dry_run 只读不写库，失败没有「结果未确认」语义：优先服务端 message。 */
async function formatPrefetchError(error: unknown): Promise<string> {
  if (error instanceof HTTPError) {
    const body = await error.response
      .json<ApiResponse<unknown>>()
      .catch(() => null);
    if (body?.message) return body.message;
  }
  return "预览加载失败，请重试";
}
