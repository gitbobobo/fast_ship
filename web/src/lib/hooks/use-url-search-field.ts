import { useEffect, useState, type ChangeEvent } from "react";

/**
 * 输入框的值直接绑 URL query 时，React Router 的导航在 startTransition 里排队，
 * value prop 滞后于 DOM；React 在输入事件结束后用 props.value 回写 DOM，会打断
 * 输入法组合并吃掉快速键入的字符。这里让输入框读本地草稿（同步更新），URL 只作
 * 输出；输入框未聚焦时（前进/后退、重置筛选、带参链接进入、失焦后）用 URL 回填。
 *
 * 聚焦状态用 state 而非 ref：聚焦期间 URL 变了不会回填，若焦点离开就不再有任何
 * 触发点，输入框会一直显示与 URL 不一致的旧内容。失焦本身要引起一次收敛。
 */
export function useUrlSearchField(
  urlValue: string,
  write: (next: string) => void,
) {
  const [draft, setDraft] = useState(urlValue);
  const [focused, setFocused] = useState(false);

  useEffect(() => {
    if (!focused) setDraft(urlValue);
  }, [urlValue, focused]);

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
