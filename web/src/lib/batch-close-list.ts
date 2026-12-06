/**
 * 代理输出的关闭清单解析（格式 v1），纯函数无副作用，供批量关闭弹窗与
 * 单测共用：
 *
 * ```
 * fast-ship-close v1
 * <issue_id> completed      # INT-12 标题 理由
 * <issue_id> not_planned    # GH-34 标题 理由
 * ```
 */

/** 关闭原因，域与契约 IssueBatchCloseItem.state_reason 一致 */
export type BatchCloseListReason = "completed" | "not_planned";

export interface ParsedCloseEntry {
  /** 原始文本中的行号（从 1 起），便于用户对照 */
  lineNumber: number;
  /** 去首尾空白后的原文（注释保留） */
  raw: string;
  /** 解析成功时的 issue UUID */
  issueId?: string;
  /** 解析成功时的关闭原因 */
  stateReason?: BatchCloseListReason;
  /** 是否可发给后端（非法行与被重复覆盖的行均为 false） */
  valid: boolean;
  /** 无效/重复行的展示原因 */
  note?: string;
  /** 同一 issue_id 在后面行再次出现，本行按 last-wins 丢弃 */
  duplicate?: boolean;
}

export interface ParsedCloseList {
  entries: ParsedCloseEntry[];
  /** 首个非空行不是 v1 头行时给出整体错误，entries 为空 */
  error?: string;
}

const CLOSE_LIST_HEADER = "fast-ship-close v1";

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function isCodeFence(line: string): boolean {
  return line.startsWith("```");
}

/**
 * 把文本解析成条目列表。头行缺失整体报错；围栏行、空行与纯注释行跳过；`#`
 * 及其后是给人看的注释；无法解析的行保留行号与原文进入结果，不作废其余行；
 * 同一 issue_id 以最后一行为准（最后一行原因非法时该问题整组不提交，不让前一行
 * 顶替）；issue_id 统一按小写归一，避免后端按二进制比较时同一条被当成两条。
 */
export function parseBatchCloseList(text: string): ParsedCloseList {
  const lines = text.split("\n");
  let headerSeen = false;
  const entries: ParsedCloseEntry[] = [];

  for (let i = 0; i < lines.length; i++) {
    const raw = lines[i].trim();
    if (!raw || isCodeFence(raw)) continue;

    if (!headerSeen) {
      if (raw !== CLOSE_LIST_HEADER) {
        return {
          entries: [],
          error: `不是可识别的关闭清单：首行应为 ${CLOSE_LIST_HEADER}`,
        };
      }
      headerSeen = true;
      continue;
    }

    // `#` 及其后是给人看的注释，解析直接忽略；整行只有注释时与围栏一样跳过
    const hashIndex = raw.indexOf("#");
    const content = (hashIndex >= 0 ? raw.slice(0, hashIndex) : raw).trim();
    if (!content) continue;
    const parts = content.split(/\s+/).filter(Boolean);

    const uuid = UUID_RE.test(parts[0]) ? parts[0].toLowerCase() : undefined;
    const reason = parts[1] as BatchCloseListReason | undefined;
    const entry: ParsedCloseEntry = { lineNumber: i + 1, raw, issueId: uuid, valid: false };
    if (
      uuid &&
      parts.length === 2 &&
      (reason === "completed" || reason === "not_planned")
    ) {
      entry.stateReason = reason;
      entry.valid = true;
    } else {
      entry.note = "无法解析";
    }
    entries.push(entry);
  }

  if (!headerSeen) {
    return {
      entries: [],
      error: `不是可识别的关闭清单：缺少 ${CLOSE_LIST_HEADER} 头行`,
    };
  }

  // 同一 issue_id 出现多次：以最后一行为准。最后一行本身写错（原因非法）时，
  // 不能拿前一行顶替——那会违背 last-wins，也会把用户明确改过的意图丢掉。
  const lastIndexByIssueId = new Map<string, number>();
  const occurrenceCount = new Map<string, number>();
  entries.forEach((entry, index) => {
    if (!entry.issueId) return;
    lastIndexByIssueId.set(entry.issueId, index);
    occurrenceCount.set(entry.issueId, (occurrenceCount.get(entry.issueId) ?? 0) + 1);
  });
  entries.forEach((entry, index) => {
    if (!entry.issueId) return;
    const repeated = (occurrenceCount.get(entry.issueId) ?? 1) > 1;
    if (index === lastIndexByIssueId.get(entry.issueId)) {
      if (!entry.valid && repeated) {
        entry.note = "重复行里最后一行无法解析，该问题不会提交";
      }
      return;
    }
    entry.duplicate = true;
    entry.valid = false;
    entry.note = "重复，已按最后一行";
  });

  return { entries };
}

/** 可发给后端的条目：解析成功且未被重复覆盖。 */
export function selectSubmitableEntries(
  entries: ParsedCloseEntry[],
): ParsedCloseEntry[] {
  return entries.filter((entry) => entry.valid);
}
