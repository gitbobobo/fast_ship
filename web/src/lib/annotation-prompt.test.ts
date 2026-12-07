import { describe, expect, it } from "vitest";
import {
  annotationFilterArgs,
  buildAnnotationPrompt,
} from "./annotation-prompt";

const BASE = {
  projectId: "proj-1",
  filters: {},
  openCount: 3,
  resolvedCount: 5,
};

describe("buildAnnotationPrompt", () => {
  it("embeds project id, filter args and open/resolved counts", () => {
    const prompt = buildAnnotationPrompt(BASE);
    expect(prompt).toContain("项目ID：proj-1");
    expect(prompt).toContain("project_id=proj-1；status=open");
    expect(prompt).toContain("未解决标注 3 条，已解决 5 条");
    expect(prompt).toContain("fastship_list_screenshot_annotations");
    expect(prompt).toContain("fastship_resolve_screenshot_annotation");
  });

  it("describes the three dimensions and keeps the untagged bucket", () => {
    const prompt = buildAnnotationPrompt({
      ...BASE,
      filters: {
        platform: ["ios", "__none__"],
        locale: ["zh-CN"],
        theme: ["dark"],
      },
    });
    expect(prompt).toContain("平台: ios、未标注");
    expect(prompt).toContain("语言: zh-CN");
    expect(prompt).toContain("亮度: dark");
    expect(prompt).toContain("platform=ios,__none__");
    expect(prompt).toContain("locale=zh-CN");
    expect(prompt).toContain("theme=dark");
  });

  it("points at MCP tools only, never at a skill or an API key", () => {
    const prompt = buildAnnotationPrompt(BASE);
    expect(prompt).toContain("Fast Ship MCP");
    expect(prompt).toContain("fastship_get_annotation_image");
    expect(prompt).not.toContain("技能");
    expect(prompt).not.toContain("npx skills add");
    expect(prompt).not.toContain("API Key");
    // 引用块行都以 > 开头；正文与引用块之间空行分隔
    const [body, block] = prompt.split("\n\n>");
    expect(body).toContain("不要提交代码");
    expect(block).toContain("项目ID");
  });

  it("renders a valid prompt for an empty scope (button is disabled upstream)", () => {
    const prompt = buildAnnotationPrompt({ ...BASE, openCount: 0 });
    expect(prompt).toContain("未解决标注 0 条");
    expect(prompt).toContain("status=open");
    // 模板本身不分支：引用块与正文仍然完整
    expect(prompt.split("\n\n>").length).toBe(2);
  });
});

describe("annotationFilterArgs", () => {
  it("always pins status=open and omits empty dimensions", () => {
    expect(annotationFilterArgs({})).toEqual({ status: "open" });
    expect(annotationFilterArgs({ theme: ["light"] })).toEqual({
      theme: "light",
      status: "open",
    });
  });

  it("joins multi-value dimensions with commas and keeps __none__ as-is", () => {
    expect(
      annotationFilterArgs({ platform: ["web&app", "ios#2", "__none__"] }),
    ).toEqual({ platform: "web&app,ios#2,__none__", status: "open" });
  });
});
