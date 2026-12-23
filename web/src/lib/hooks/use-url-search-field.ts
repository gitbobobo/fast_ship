import { useEffect, useState, type ChangeEvent } from "react";

const readers = new Map<string, () => string>();

/**
 * 从地址栏读某个 query 字段的读取器，按字段名缓存，保证引用稳定
 * （hook 用它当 effect 依赖，每次渲染新建函数会反复重绑 popstate 监听）。
 */
export function urlSearchValue(key: string) {
  let read = readers.get(key);
  if (!read) {
    read = () => new URLSearchParams(window.location.search).get(key) ?? "";
    readers.set(key, read);
  }
  return read;
}

/**
 * 输入框的值直接绑 URL query 时，React Router 的导航在 startTransition 里排队，
 * value prop 滞后于 DOM；React 在输入事件结束后用 props.value 回写 DOM，会打断
 * 输入法组合并吃掉快速键入的字符。这里让输入框读本地草稿（同步更新），URL 只作
 * 输出；输入框未聚焦时（前进/后退、重置筛选、带参链接进入、失焦后）用 URL 回填。
 *
 * 聚焦状态用 state 而非 ref：聚焦期间 URL 变了不会回填，若焦点离开就不再有任何
 * 触发点，输入框会一直显示与 URL 不一致的旧内容。失焦本身要引起一次收敛。
 *
 * 聚焦时按浏览器后退/前进（Cmd+[ / Alt+←）既不移动焦点也不触发 blur，靠 popstate
 * 回填。这时不能等路由提交后再比 urlValue：路由的 popstate 监听在 BrowserRouter 的
 * layout 阶段注册，一定早于这里 passive 阶段的监听，事件到达时它已经提交过一轮，
 * 回填 effect 早已跳过。改成在事件里直接读地址栏——浏览器在派发 popstate 前已经
 * 把 URL 换好了，读到的就是目标值。
 */
export function useUrlSearchField(
  urlValue: string,
  write: (next: string) => void,
  readUrl?: () => string,
) {
  const [draft, setDraft] = useState(urlValue);
  const [focused, setFocused] = useState(false);

  useEffect(() => {
    if (focused) return;
    // 地址栏可能已经领先于滞后的 urlValue：setSearchParams 的 React 提交排在
    // transition 里，而 history 是同步写好的。能读地址栏就按地址栏收敛，
    // 否则失焦瞬间会把草稿打回上一帧的旧值再自愈回来。
    setDraft(readUrl ? readUrl() : urlValue);
  }, [urlValue, focused, readUrl]);

  useEffect(() => {
    if (!readUrl) return;
    const onPopState = () => setDraft(readUrl());
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, [readUrl]);

  return {
    value: draft,
    onChange: (event: ChangeEvent<HTMLInputElement>) => {
      setDraft(event.target.value);
      write(event.target.value);
    },
    onFocus: () => {
      setFocused(true);
    },
    onBlur: () => {
      setFocused(false);
    },
  };
}
