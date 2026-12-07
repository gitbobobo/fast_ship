import { describe, expect, it } from "vitest";

import {
  buildIssuePrompt,
  DEFAULT_ISSUE_PROMPTS,
  normalizeIssuePrompts,
} from "./issue-prompt";

const APPENDED_BLOCK = `> 以下信息由 Fast Ship 附加。请通过已连接的 Fast Ship MCP 处理该问题。
> 先调用 fastship_get_issue 核对项目与问题，并读协作区与相关评论（fastship_list_comments）。
> 未连接 Fast Ship MCP 或没有所需工具时，提示用户连接或更新 Fast Ship MCP，然后停在当前步骤；不要索取 API Key，也不要安装技能或脚本。
> 收到 insufficient_scope 就提示用户为该项目重新授权读写，等新授权完成后再继续；不要用原令牌反复重试。
> 确认开工后调用 fastship_set_workflow_status 置 in_progress。
> 仅在用户确认决策后调用 fastship_set_collab_document 写共识：写前先重读，用户已清空的内容不要写回。
> 仅在用户允许且确实创建了 PR 时调用 fastship_attach_pull_request 关联并读回确认；PR 合并后调用 fastship_sync_pull_requests 并检查 failures。无 PR 的任务跳过这两步。
> 交付后写一段用户能读懂的前后变化总结（fastship_set_collab_document，kind=summary）：总结同样先读后写，不要覆盖用户已清空的内容；置 done 并读回。
> 置 done 不代表获准关单、提交或推送代码。
> 项目ID：p1
> 问题ID：i1`;

describe("buildIssuePrompt", () => {
  it("puts template content first, then a system-appended quote block", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "请处理此问题",
    });

    expect(prompt).toBe(`请处理此问题\n\n${APPENDED_BLOCK}`);
  });

  it("has no /fast-ship prefix and ends the reference block with the issue id", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "自定义指令",
    });

    expect(prompt.startsWith("自定义指令")).toBe(true);
    expect(prompt).not.toContain("/fast-ship");
    // 不再引导安装技能与脚本：旧口径的技能与安装命令不应出现
    expect(prompt).not.toContain("npx skills");
    expect(prompt).not.toContain("--skill fast-ship");
    expect(prompt).not.toContain("fast-ship 技能");
    expect(prompt).toContain("已连接的 Fast Ship MCP");
    expect(prompt).toContain("不要索取 API Key");
    expect(prompt.endsWith("> 问题ID：i1")).toBe(true);
    // 附加块每行都在引用块内
    for (const line of prompt.split("\n").slice(3)) {
      expect(line.startsWith("> ")).toBe(true);
    }
  });

  it("embeds custom content verbatim including surrounding whitespace", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "  保留前后空格  ",
    });

    expect(prompt.startsWith("  保留前后空格  \n\n> 以下信息")).toBe(true);
  });

  it("appends the recommendation reason as the last quoted lines, only when given", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "请处理此问题",
      reason: "先做能解锁后续工作\n第二行",
    });

    expect(prompt).toBe(
      `请处理此问题\n\n${APPENDED_BLOCK}\n> 推荐理由：先做能解锁后续工作\n> 第二行`,
    );
  });

  it("omits the reason line when the reason is blank", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "请处理此问题",
      reason: "   ",
    });

    expect(prompt).not.toContain("推荐理由");
    expect(prompt.endsWith("> 问题ID：i1")).toBe(true);
  });

  it("trims trailing newlines from the template before appending the block", () => {
    // 尾部换行先裁剪：模板末尾空行不产生引用块前的多余空行
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "模板正文\n\n\n",
    });

    expect(prompt).toBe(`模板正文\n\n${APPENDED_BLOCK}`);
  });

  it("renders only the appended block when content is empty", () => {
    const prompt = buildIssuePrompt({
      projectId: "p1",
      issueId: "i1",
      content: "",
    });

    expect(prompt).toBe(APPENDED_BLOCK);
  });
});

describe("normalizeIssuePrompts", () => {
  it("returns a single default entry for null/undefined/empty", () => {
    for (const input of [null, undefined, []]) {
      const result = normalizeIssuePrompts(input);
      expect(result).toHaveLength(1);
      expect(result[0].id).toBe("default");
      expect(result[0].name).toBe("默认");
      expect(result[0].content).toBe("请处理此问题");
    }
  });

  it("returns a copy that is independent from the DEFAULT_ISSUE_PROMPTS constant", () => {
    const result = normalizeIssuePrompts(null);
    result[0].id = "mutated";
    result[0].content = "changed";

    expect(DEFAULT_ISSUE_PROMPTS[0].id).toBe("default");
    expect(DEFAULT_ISSUE_PROMPTS[0].content).toBe("请处理此问题");
  });

  it("returns non-empty arrays preserving order, content and preferences", () => {
    const input: IssuePrompt[] = [
      { id: "a", name: "A", content: "内容A" },
      {
        id: "b",
        name: "B",
        content: "内容B",
        preferences: { environment: "e1", workspace: "root" },
      },
    ];
    const result = normalizeIssuePrompts(input);

    expect(result).toHaveLength(2);
    expect(result.map((p) => p.id)).toEqual(["a", "b"]);
    expect(result[0]).toEqual(input[0]);
    expect(result[1]).toEqual(input[1]);
    expect(result[1].preferences).toEqual({
      environment: "e1",
      workspace: "root",
    });
  });

  it("returns copies whose mutation does not affect the source array", () => {
    const input: IssuePrompt[] = [
      { id: "a", name: "A", content: "内容A" },
    ];
    const result = normalizeIssuePrompts(input);
    result[0].id = "changed";

    expect(input[0].id).toBe("a");
  });
});
