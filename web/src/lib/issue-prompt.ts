export interface IssuePromptInput {
  projectId: string;
  issueId: string;
  content: string;
  /** 推荐理由；仅推荐入口传入，追加为引用块最后一行。 */
  reason?: string;
}

export const DEFAULT_ISSUE_PROMPT_CONTENT = "请处理此问题";

export const DEFAULT_ISSUE_PROMPTS: IssuePrompt[] = [
  {
    id: "default",
    name: "默认",
    content: DEFAULT_ISSUE_PROMPT_CONTENT,
  },
];

export function normalizeIssuePrompts(
  prompts: IssuePrompt[] | null | undefined,
): IssuePrompt[] {
  if (!prompts || prompts.length === 0) {
    return DEFAULT_ISSUE_PROMPTS.map((p) => ({ ...p }));
  }
  return prompts.map((p) => ({ ...p }));
}

/**
 * 提示词 = 模板正文 + 结尾的 Markdown 引用块。引用块完全由系统生成：
 * 指引 Agent 通过已连接的 Fast Ship MCP 完成接单闭环（工具口径见
 * docs/internal/oauth-mcp.md）、附项目/问题 ID；推荐理由仅推荐场景出现。
 * 不再有 /fast-ship 前缀，也不再引导安装技能或脚本。
 */
export function buildIssuePrompt(input: IssuePromptInput): string {
  // 尾部换行不进正文：模板末尾的空行会渲染成引用块前的多余空行。
  const content = input.content.replace(/\n+$/, "");
  const lines = [
    "以下信息由 Fast Ship 附加。请通过已连接的 Fast Ship MCP 处理该问题。",
    "先调用 fastship_get_issue 核对项目与问题，并读协作区与相关评论（fastship_list_comments）。",
    "未连接 Fast Ship MCP 或没有所需工具时，提示用户连接或更新 Fast Ship MCP，然后停在当前步骤；不要索取 API Key，也不要安装技能或脚本。",
    "收到 insufficient_scope 就提示用户为该项目重新授权读写，等新授权完成后再继续；不要用原令牌反复重试。",
    "确认开工后调用 fastship_set_workflow_status 置 in_progress。",
    "仅在用户确认决策后调用 fastship_set_collab_document 写共识：写前先重读，用户已清空的内容不要写回。",
    "仅在用户允许且确实创建了 PR 时调用 fastship_attach_pull_request 关联并读回确认；PR 合并后调用 fastship_sync_pull_requests 并检查 failures。无 PR 的任务跳过这两步。",
    "交付后写一段用户能读懂的前后变化总结（fastship_set_collab_document，kind=summary）：总结同样先读后写，不要覆盖用户已清空的内容；置 done 并读回。",
    "置 done 不代表获准关单、提交或推送代码。",
    `项目ID：${input.projectId}`,
    `问题ID：${input.issueId}`,
  ];
  const reason = input.reason?.trim();
  if (reason) {
    const reasonLines = reason.split("\n");
    lines.push(`推荐理由：${reasonLines[0]}`, ...reasonLines.slice(1));
  }
  const block = lines.map((line) => `> ${line}`).join("\n");
  return content ? `${content}\n\n${block}` : block;
}
