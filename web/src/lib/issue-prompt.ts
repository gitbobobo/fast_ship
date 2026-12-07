export interface IssuePromptInput {
  projectId: string;
  issueId: string;
  /** 问题编号（INT-xxx / GH-xxx），与网页链接一起让 Agent 不必先查就能定位。 */
  issueReference: string;
  content: string;
  /** 推荐理由；仅推荐入口传入，追加为引用块最后一行。 */
  reason?: string;
}

export const DEFAULT_ISSUE_PROMPT_CONTENT = "请处理此问题";

/** 问题详情页的站内路径；origin 在模块内取，调用方不必各传一份。 */
export function issueURL(projectId: string, issueId: string): string {
  return `${window.location.origin}/projects/${projectId}/issues/${issueId}`;
}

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
 * 提示词 = 模板正文 + 结尾的 Markdown 引用块。引用块只交代两件事：处理问题
 * 要走已连接的 Fast Ship MCP（工具口径见 docs/internal/oauth-mcp.md），以及
 * 问题编号与网页链接；推荐理由仅推荐场景出现。流程细节留给 MCP 工具与文档，
 * 不在提示词里复述。
 */
export function buildIssuePrompt(input: IssuePromptInput): string {
  // 尾部换行不进正文：模板末尾的空行会渲染成引用块前的多余空行。
  const content = input.content.replace(/\n+$/, "");
  const lines = [
    "以下信息由 Fast Ship 附加。请通过已连接的 Fast Ship MCP 管理问题。",
    `问题编号：${input.issueReference}`,
    `问题链接：${issueURL(input.projectId, input.issueId)}`,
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
