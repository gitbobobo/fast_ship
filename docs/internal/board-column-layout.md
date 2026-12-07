# 看板列宽布局（INT-248）

项目看板 `/projects/<id>/board` 的四列宽度与问题标题行数由看板横向滚动
容器自身的宽度驱动。此前列宽写死 `min-w-[280px] max-w-[320px] flex-1`，
宽屏下四列各自最多 320px，右侧大片留白，标题两行即截断。

## 宽度来源

W = 看板横向滚动容器的 `clientWidth`（`web/src/routes/board/index.tsx`
里 `flex flex-1 overflow-x-auto` 的那个 div），即四列与列间距实际
可用的宽度，不含侧栏与页面内边距。用 `ResizeObserver` 观测该容器，缩放
窗口、折叠侧栏即时生效；不使用屏幕断点、用户开关或 `matchMedia`。

列间距不用 tailwind `gap-4` 类：它按 `var(--spacing)` 换算，浏览器默认
字号一变实际间距就漂移，公式却按固定 px 算，阈值附近会多出横向滚动。
容器改用内联 `style={{ columnGap: BOARD_COLUMN_GAP_PX }}`，
「实际间距」与「公式里的间距」共用同一常量。

容器节点挂载后，观测逻辑会同步读一次 `clientWidth`（vitest 的 happy-dom
没有布局引擎，读到 0，按 compact 档保底），随后 `ResizeObserver` 持续
跟进，不存在「测不到宽度」的状态。页面因此总是把实测宽度算出的 `layout`
传给列组件，列组件只保留这一个列宽来源。

## 阈值与两档规则

阈值 T = 4×320 + 3×gap = 1328（gap = `BOARD_COLUMN_GAP_PX` = 16px；列数
取 `COLUMNS.length`，增删列时公式自动跟随）。全部数值集中在
`web/src/routes/board/lib/column-layout.ts` 的
`computeBoardColumnLayout(containerWidth)`，返回
`{ mode, columnWidth, titleLineClamp }`：

| 档位 | 条件 | 列宽 | 标题 |
| --- | --- | --- | --- |
| compact | W ≤ 1328 | clamp((W − 3×gap)/4, 280, 320) | 最多两行 |
| wide | W > 1328 | clamp((W − 3×gap)/4, 280, 480) | 最多三行 |

- compact 档与旧版视觉一致：W=1328 时每列正好 320；W<1168 时每列 280，
  靠横向滚动承载。
- wide 档四列等宽放宽到最多 480；达到 480 后多余空间留在右侧（列不再
  拉伸，`flex: 0 0 auto`），例如 W=2200 时四列共占 1968，右侧留 232。
- 列宽不取整：clientWidth 是整数时 (W − 3×gap)/4 只产生 .25/.5/.75，
  浏览器可精确渲染，且 4×列宽 + 3×gap 恒等于 W，不会产生溢出滚动。
- 标题行数只跟档位走（`line-clamp-2`/`line-clamp-3` 类切换）；line-clamp
  不占位，短标题不预留行高。拖拽浮层与被拖卡片保持同一行数档位。
- **阈值处行数阶跃是有意为之**：W 跨过 1328 时列宽只多 0.25px，而标题从
  两行变三行，长标题卡片会同时各长一行。这是「宽屏档才允许多读一行」的
  直接后果，不按实际列宽做多档过渡（否则宽屏下 320–480px 之间会有一段
  既不完整也不紧凑的模糊区间）。

## 为什么由容器宽度驱动

四列能否放宽只取决于四列实际分到的宽度，而侧栏折叠、窗口缩放、页面内
边距都会改变这个宽度。屏幕断点无法表达「侧栏折叠后同一屏幕宽度下可用
宽度不同」，直接观测容器是最简单且永远自洽的信号。列宽与行数只由 W 决
定：空列、列筛选、各列问题数量都不影响布局。

不变式：列顺序、左对齐、列内纵向滚动、跨列拖拽、`usePersistedScroll`
的横向滚动位置恢复全部保持原状；本规则是纯前端布局，server 无改动。
