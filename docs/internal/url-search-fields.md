# URL 受控输入框（搜索框）

列表页的搜索框常把值存在 URL query 里（`?q=…`），这样刷新、前进/后退、分享链接都能还原。
但**不能把 `<Input value={searchParams.get("q") ?? ""}>` 直接绑到 URL 上**。

## 为什么

react-router 7 的 `BrowserRouter` 默认把 history 更新包在 `React.startTransition` 里，
`setSearchParams` 引发的重渲染是低优先级、异步提交的，`value` prop 因此滞后于 DOM。
React 在输入事件处理结束后会用上一次已提交的 props 值回写 DOM（`restoreStateOfTarget`），
于是每个按键的瞬间 DOM 都被重置回旧值：

- 中文输入法组合被打断，拼音变成普通文本，下一次按键重新开组合，提交后叠成
  `nninihnihanihao你好`；
- ASCII 快速连打掉字，`abcdefghij` → `abefghij`。

同一个机制在 `setTimeout`、防抖回写、任何非同步的状态来源下都能复现，与中文输入法无关。

## 怎么做

用 `web/src/lib/hooks/use-url-search-field.ts`：输入框读本地草稿（同步 `setState`），
URL 只作输出；输入框未聚焦时用 URL 值回填草稿（前进/后退、重置筛选、带参链接进入、失焦后）。
聚焦状态用 `useState` 而不是 `ref`——聚焦期间 URL 变化不回填，失焦必须再收敛一次，
否则输入框会一直显示与 URL 不一致的旧值。

另一条同类路径是聚焦时按 Cmd+[ / Alt+←：浏览器内回退不移动焦点、不触发 `blur`，
靠 `popstate` 回填。**回填不能等路由提交后再比对 `urlValue`**：`BrowserRouter` 的
`popstate` 监听在父组件 `useLayoutEffect` 里注册，一定早于页面里 `useEffect` 注册的
监听，事件到达时路由已经提交过一轮、回填 effect 早已跳过，于是输入框停留在旧草稿；
若再用一个「待回填」标记等下次提交，标记会滞留，行为取决于操作顺序。
正确做法是在事件里直接读地址栏：浏览器派发 `popstate` 前已经把 URL 换好了。
hook 的第三个参数就是干这个的——传 `urlSearchValue(key)`（按字段名缓存，引用稳定）。

同一个参数也用于「未聚焦时的收敛」：`setSearchParams` 的 React 提交排在 transition 里，
而 history 是同步写好的，失焦那一次渲染拿到的 `urlValue` 可能还落后一帧，用它回填会把
草稿打回旧值再自愈。所以未聚焦时也优先读地址栏（没有 `readUrl` 时才退回 `urlValue`）。

```tsx
const issueQueryField = useUrlSearchField(
  issueQuery,
  (next) => updateSearchParams({ q: next.trim() ? next : null }, true),
  urlSearchValue("q"),
);

<Input {...issueQueryField} placeholder="搜索标题、编号或作者" />;
```

接线时保留各页原有的参数规则（判空、是否重置 `page`）。取数、筛选按钮的启用状态继续读 URL 值，
输入与 URL 之间一个按键的滞后是预期的。

搜索文本不要复用那种把 `"all"` 当哨兵值的 `updateSearchParams`（它会把
`q=all` 直接删掉，用户搜字面量 `all` 就没了），自由文本参数要自己写
`URLSearchParams`。

已接线的输入框：

| 文件 | 输入框 |
| --- | --- |
| `web/src/routes/issues/index.tsx` | 搜索标题、编号或作者 |
| `web/src/routes/logs/index.tsx` | `run_id`、运行 source |
| `web/src/routes/logs/$runId.tsx` | 搜索消息内容 |

`datetime-local` 的筛选输入保持直绑 URL：没有输入法组合，选择器一次写入完整值。

## 不要用这些替代

- `<BrowserRouter useTransitions={false}>`：能治，但改动全站导航的并发语义。
- `flushSync` 包 `setSearchParams`：实测会把值弄空。
- 加 debounce：仍然是异步回写，问题照旧。
