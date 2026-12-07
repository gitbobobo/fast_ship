import { describe, expect, it } from "vitest";
import {
  BOARD_COLUMN_COMPACT_THRESHOLD_PX,
  BOARD_COLUMN_GAP_PX,
  computeBoardColumnLayout,
} from "./column-layout";

describe("computeBoardColumnLayout", () => {
  // 四档验收：列宽 = clamp((W − 3×gap)/4, 280, 档位上限)，行数跟档位
  it.each([
    { width: 1024, expectedColumnWidth: 280, expectedLineClamp: 2 },
    { width: 1328, expectedColumnWidth: 320, expectedLineClamp: 2 },
    { width: 1648, expectedColumnWidth: 400, expectedLineClamp: 3 },
    { width: 2200, expectedColumnWidth: 480, expectedLineClamp: 3 },
  ])(
    "W=$width → 列宽 $expectedColumnWidth / 标题 $expectedLineClamp 行",
    ({ width, expectedColumnWidth, expectedLineClamp }) => {
      const layout = computeBoardColumnLayout(width);
      expect(layout.columnWidth).toBe(expectedColumnWidth);
      expect(layout.titleLineClamp).toBe(expectedLineClamp);
    },
  );

  it("阈值 1328 属于紧凑档，1329 起进入宽屏档", () => {
    expect(BOARD_COLUMN_COMPACT_THRESHOLD_PX).toBe(1328);
    expect(computeBoardColumnLayout(1328).mode).toBe("compact");
    expect(computeBoardColumnLayout(1329).mode).toBe("wide");
    expect(computeBoardColumnLayout(1329).titleLineClamp).toBe(3);
  });

  it("W=2200 时四列共占 1968，剩余 232 留在右侧而不是拉伸列", () => {
    const layout = computeBoardColumnLayout(2200);
    const totalColumnsWidth = 4 * layout.columnWidth + 3 * BOARD_COLUMN_GAP_PX;
    expect(totalColumnsWidth).toBe(1968);
    expect(2200 - totalColumnsWidth).toBe(232);
    expect(layout.mode).toBe("wide");
  });

  it("容器过窄时列宽保底 280，靠横向滚动承载", () => {
    const layout = computeBoardColumnLayout(600);
    expect(layout.columnWidth).toBe(280);
    expect(layout.mode).toBe("compact");
  });

  it("列宽不取整，保留 (W − 3×gap)/4 的原始小数", () => {
    // (1330 − 48)/4 = 320.5
    expect(computeBoardColumnLayout(1330).columnWidth).toBe(320.5);
    // (1203 − 48)/4 = 288.75，与旧版 flex 布局的分宽完全一致，且四列与间距之和恒等于 W
    const layout = computeBoardColumnLayout(1203);
    expect(layout.columnWidth).toBe(288.75);
    expect(4 * layout.columnWidth + 3 * BOARD_COLUMN_GAP_PX).toBe(1203);
  });
});
