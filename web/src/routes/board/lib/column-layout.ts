/**
 * 看板四列布局决策：由看板横向滚动容器自身的 clientWidth W 驱动（不含侧栏与页面内边距），
 * 组件只负责观测容器宽度并传递结果，所有数值规则集中在这里（见 docs/internal/board-column-layout.md）。
 */

/** 列数固定为四列；列间距同时用作看板滚动容器的内联 columnGap（见 index.tsx），
 *  保证「实际间距」与「公式里的间距」只有这一个来源 */
export const BOARD_COLUMN_COUNT = 4;
export const BOARD_COLUMN_GAP_PX = 16;

/** 紧凑档列宽上限，等于旧版 max-w-[320px]；下限 280 对应旧版 min-w-[280px] */
export const BOARD_COLUMN_MIN_WIDTH_PX = 280;
export const BOARD_COLUMN_COMPACT_MAX_WIDTH_PX = 320;
/** 宽屏档列宽上限：达到后多余空间留在右侧，不再拉伸列 */
export const BOARD_COLUMN_WIDE_MAX_WIDTH_PX = 480;

/**
 * 紧凑/宽屏分档阈值：W ≤ T 时 (W − 3×gap)/4 最多到 320，列宽沿用旧版视觉；
 * W > T 后列才有余量放宽到 480。
 */
export const BOARD_COLUMN_COMPACT_THRESHOLD_PX =
  BOARD_COLUMN_COUNT * BOARD_COLUMN_COMPACT_MAX_WIDTH_PX +
  (BOARD_COLUMN_COUNT - 1) * BOARD_COLUMN_GAP_PX; // 4×320 + 3×16 = 1328

export type BoardColumnLayoutMode = "compact" | "wide";

export interface BoardColumnLayout {
  mode: BoardColumnLayoutMode;
  /** 列宽像素值；clientWidth 为整数时只会出现 .25/.5/.75 的亚像素，浏览器可精确渲染 */
  columnWidth: number;
  /** 问题标题 line-clamp 行数：紧凑档两行，宽屏档三行 */
  titleLineClamp: 2 | 3;
}

/**
 * 由容器宽度计算列宽与标题行数。列宽只取决于 W：空列、列筛选、各列问题数量都不影响；
 * 标题行数跟随分档，行数变化不预留行高（line-clamp 本身就不占位）。
 */
export function computeBoardColumnLayout(
  containerWidth: number,
): BoardColumnLayout {
  // clientWidth 本就是整数，这里仍向下取整兜底非整数值
  const width = Number.isFinite(containerWidth)
    ? Math.max(0, Math.floor(containerWidth))
    : 0;
  const isWide = width > BOARD_COLUMN_COMPACT_THRESHOLD_PX;
  const maxWidth = isWide
    ? BOARD_COLUMN_WIDE_MAX_WIDTH_PX
    : BOARD_COLUMN_COMPACT_MAX_WIDTH_PX;
  const usable = width - (BOARD_COLUMN_COUNT - 1) * BOARD_COLUMN_GAP_PX;
  // 不取整：clientWidth 是整数时商只产生 .25/.5/.75，浏览器可精确渲染，
  // 且 4×列宽 + 3×间距 恒等于 W，不会产生溢出滚动
  const columnWidth = Math.min(
    maxWidth,
    Math.max(BOARD_COLUMN_MIN_WIDTH_PX, usable / BOARD_COLUMN_COUNT),
  );
  return {
    mode: isWide ? "wide" : "compact",
    columnWidth,
    titleLineClamp: isWide ? 3 : 2,
  };
}
