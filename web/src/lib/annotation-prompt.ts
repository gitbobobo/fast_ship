// 截图标注处理的固定中文提示词模板（INT-99 / INT-247）。
// 结构与 buildIssuePrompt 一致：正文 + 结尾「> 」引用块；单处维护，
// 指引 Agent 用已连接的 Fast Ship MCP 逐条处理标注，不内联任何凭证。

import { SCREENSHOT_NONE } from "./screenshots";

/** 当前筛选范围描述：三维过滤 + 状态计数 */
export interface AnnotationPromptFilters {
  platform?: string[];
  locale?: string[];
  theme?: string[];
}

export interface AnnotationPromptInput {
  projectId: string;
  filters: AnnotationPromptFilters;
  /** 筛选范围内 open 状态的标注数 */
  openCount: number;
  /** 筛选范围内 resolved 状态的标注数 */
  resolvedCount: number;
}

/** 把一个维度的选中值转成给 Agent 看的描述：空 = 未过滤 */
function describeDimension(
  name: string,
  values: string[] | undefined,
): string | null {
  if (!values || values.length === 0) return null;
  const labels = values.map((v) => (v === SCREENSHOT_NONE ? "未标注" : v));
  return `${name}: ${labels.join("、")}`;
}

/** 组装 MCP 工具的多值参数：逗号分隔，未标注桶用 __none__。
 * 恒带 status=open（只处理未解决标注），维度未选中时不出现该键。 */
export function annotationFilterArgs(
  filters: AnnotationPromptFilters,
): Record<string, string> {
  const args: Record<string, string> = {};
  if (filters.platform?.length) args.platform = filters.platform.join(",");
  if (filters.locale?.length) args.locale = filters.locale.join(",");
  if (filters.theme?.length) args.theme = filters.theme.join(",");
  args.status = "open";
  return args;
}

/**
 * 处理标注意见的固定模板：正文交代任务与边界，引用块附项目 ID、
 * 过滤条件、计数与 MCP 工具指引。open 为 0 时调用方应禁用入口，
 * 模板本身不做分支（见 annotation-prompt.test.ts 的空范围断言）。
 */
export function buildAnnotationPrompt(input: AnnotationPromptInput): string {
  const filterArgs = Object.entries(annotationFilterArgs(input.filters))
    .map(([key, value]) => `${key}=${value}`)
    .join("；");

  const lines = [
    `项目 ${input.projectId} 的截图上挂着你之前留下的评审标注意见，请逐条处理当前筛选范围内的未解决标注。`,
    "",
    "处理要求：",
    "1. 用 Fast Ship MCP 工具 fastship_list_screenshot_annotations 拉取待处理标注（project_id 与 status/platform/locale/theme 见引用块）。",
    "2. 逐条查看标注：用 fastship_get_annotation_image（annotation_id 传标注 ID，variant=crop）看标注区域，需要整体上下文时传 variant=full 看整图，据此定位对应界面并修改代码。",
    "3. 每处理完一条，调用 fastship_resolve_screenshot_annotation（annotation_id 传标注 ID）把该标注标为已解决。",
    "4. 无法确认或修不了的标注保持 open 不动，不要强行置 resolved。",
    "5. 只处理列表返回的标注，不碰范围外标注；全程不要提交代码、不要创建 PR。",
    "6. 处理完成后汇报：已处理 N 条、未处理 N 条（原因）、需人工确认 N 条。",
  ];

  const block = [
    "以下信息由 Fast Ship 附加。请通过已连接的 Fast Ship MCP 处理截图标注。",
    `项目ID：${input.projectId}`,
    `过滤条件：project_id=${input.projectId}；${filterArgs}`,
    describeDimension("平台", input.filters.platform),
    describeDimension("语言", input.filters.locale),
    describeDimension("亮度", input.filters.theme),
    `当前范围内未解决标注 ${input.openCount} 条，已解决 ${input.resolvedCount} 条。`,
    // 这一行尽量短：预览框窄且等宽，长句折行后会丢掉引用块的「>」前缀。
    "界面修好后用 fastship_upload_screenshot 覆盖同一变体（同 key、同平台/语言/亮度）。",
  ].filter((line): line is string => line !== null);

  const quoted = block.map((line) => `> ${line}`).join("\n");
  return `${lines.join("\n")}\n\n${quoted}`;
}
