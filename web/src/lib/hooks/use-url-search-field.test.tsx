import { fireEvent, render, screen } from "@testing-library/react";
import { useLayoutEffect } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { urlSearchValue, useUrlSearchField } from "./use-url-search-field";

// 用一个同步受控的 <input> 复现页面里的用法：值来自 hook 的草稿，URL 值只作输入。
// 真实页面里 urlValue 就是从地址栏读出来的，这里把地址栏同步成同一个值。
function Field({
  urlValue,
  write,
}: {
  urlValue: string;
  write: (next: string) => void;
}) {
  const field = useUrlSearchField(urlValue, write, urlSearchValue("q"));
  useLayoutEffect(() => {
    const target = urlValue ? `/?q=${encodeURIComponent(urlValue)}` : "/";
    if (window.location.pathname + window.location.search !== target) {
      window.history.replaceState({}, "", target);
    }
  }, [urlValue]);
  return <input aria-label="搜索" {...field} />;
}

function input() {
  return screen.getByLabelText("搜索") as HTMLInputElement;
}

afterEach(() => {
  window.history.pushState({}, "", "/");
});

describe("useUrlSearchField", () => {
  it("URL 值不变时连续输入，输入框立刻显示最新草稿", () => {
    const write = vi.fn();
    render(<Field urlValue="" write={write} />);

    fireEvent.change(input(), { target: { value: "n" } });
    expect(input().value).toBe("n");
    fireEvent.change(input(), { target: { value: "ni" } });
    expect(input().value).toBe("ni");
    fireEvent.change(input(), { target: { value: "nih" } });
    expect(input().value).toBe("nih");

    expect(write.mock.calls.map(([next]) => next)).toEqual(["n", "ni", "nih"]);
  });

  it("未聚焦时 URL 值变化（前进/后退）回填草稿", () => {
    const write = vi.fn();
    const { rerender } = render(<Field urlValue="" write={write} />);
    expect(input().value).toBe("");

    rerender(<Field urlValue="旧值" write={write} />);
    expect(input().value).toBe("旧值");
  });

  it("聚焦期间不回填，失焦后再变化才回填", () => {
    const write = vi.fn();
    const { rerender } = render(<Field urlValue="" write={write} />);

    fireEvent.focus(input());
    fireEvent.change(input(), { target: { value: "nih" } });
    rerender(<Field urlValue="n" write={write} />);
    expect(input().value).toBe("nih");

    fireEvent.blur(input());
    rerender(<Field urlValue="URL 值" write={write} />);
    expect(input().value).toBe("URL 值");
  });

  it("聚焦期间 URL 变化后失焦，立即收敛到 URL 值", () => {
    const write = vi.fn();
    const { rerender } = render(<Field urlValue="" write={write} />);

    fireEvent.focus(input());
    fireEvent.change(input(), { target: { value: "nih" } });
    rerender(<Field urlValue="abc" write={write} />);
    expect(input().value).toBe("nih");

    fireEvent.blur(input());
    expect(input().value).toBe("abc");
  });

  it("只有空格时 URL 被清空，失焦后清掉草稿里的空格", () => {
    const write = vi.fn();
    const { rerender } = render(<Field urlValue="" write={write} />);

    fireEvent.focus(input());
    fireEvent.change(input(), { target: { value: "  " } });
    // 页面把纯空格写成空参数，URL 值仍是空串，聚焦期间不回填
    rerender(<Field urlValue="" write={write} />);
    expect(input().value).toBe("  ");

    fireEvent.blur(input());
    expect(input().value).toBe("");
  });

  it("聚焦时按浏览器后退/前进，直接按地址栏回填（不等路由提交）", () => {
    const write = vi.fn();
    render(<Field urlValue="" write={write} />);

    fireEvent.focus(input());
    fireEvent.change(input(), { target: { value: "nih" } });
    expect(input().value).toBe("nih");

    // 浏览器派发 popstate 前已经换好地址栏；此时 urlValue prop 还是旧值，
    // 回填 effect 也早已跳过（路由的监听在 layout 阶段，先于 hook 的被动监听）
    window.history.pushState({}, "", "/?q=alpha");
    fireEvent.popState(window);
    expect(input().value).toBe("alpha");
  });

  it("失焦按地址栏收敛，不用还滞后的 urlValue 把草稿打回旧值", () => {
    const write = vi.fn();
    render(<Field urlValue="" write={write} />);

    fireEvent.focus(input());
    fireEvent.change(input(), { target: { value: "nih" } });
    // 页面已经把新值写进地址栏，但 setSearchParams 的 React 提交还排在 transition 里
    window.history.replaceState({}, "", "/?q=nih");
    fireEvent.blur(input());
    expect(input().value).toBe("nih");
  });

  it("write 收到每次输入的原始值（仅空格也照传）", () => {
    const write = vi.fn();
    render(<Field urlValue="" write={write} />);

    fireEvent.change(input(), { target: { value: " " } });
    expect(write).toHaveBeenLastCalledWith(" ");
    expect(input().value).toBe(" ");

    fireEvent.change(input(), { target: { value: " a b " } });
    expect(write).toHaveBeenLastCalledWith(" a b ");
    expect(input().value).toBe(" a b ");
  });
});
