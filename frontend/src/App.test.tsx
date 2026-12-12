import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, act } from "@testing-library/react";
import App from "./App";
import { apiFetch } from "./lib/runtime";
import { useAppStore } from "./store/useAppStore";

// 首屏加载态（`info` 还没回来）只有一句话 + 三颗点。
//
// 那句「正在连接服务」必须**只按文字**居中：三颗点要是在文字流里，居中的就是
// 「文字 + 点」这个整体，文字本身偏左十几像素——加载页上看得出的歪（截图复现过）。
// 所以点在文字右沿之外绝对定位，不占流宽。
describe("首屏加载态", () => {
  beforeEach(() => {
    // bootstrap 会拉 /api/info 等；这里让它永远挂着，界面就停在加载态。
    vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>(() => {})));
    useAppStore.setState({ info: null, settings: null, loading: true, error: null });
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("三颗点绝对定位在文字之外，居中的只有文字", () => {
    render(<App />);

    const text = screen.getByText("正在连接服务");
    // 文字单独包一层，这一层才是被居中的那个盒子（`<p>` 里只有它一个）。
    const box = text as HTMLElement;
    expect(box.tagName).toBe("SPAN");
    expect(box.className.split(/\s+/)).toContain("relative");
    expect(box.className.split(/\s+/)).toContain("inline-block");
    expect(box.parentElement?.tagName).toBe("P");

    const dots = box.querySelector(".loading-dots") as HTMLElement;
    expect(dots).not.toBeNull();
    const dotClasses = dots.className.split(/\s+/);
    // 不在文字流里：绝对定位到右沿之外（`left-full`），流里就不占宽度了。
    expect(dotClasses).toContain("absolute");
    expect(dotClasses).toContain("left-full");
    // 与文字垂直居中对齐。
    expect(dotClasses).toContain("inset-y-0");
  });
});

// 登录态失效的可见性：以前只在「首屏拉配置就 401」时才弹登录页，运行中（令牌
// 过期 / 被改密码）的 401 是静默的——界面停在旧数据上，用户不知道要重新登录。
// 现在请求层收到 401 会广播，App 立即切到登录页。
describe("运行中登录态失效", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("请求层回 401 时立即弹登录页，而不是静默停在错误页", async () => {
    // 先让首屏落到「无法连接服务」（bootstrap 的 fetch 直接失败，不会再卡在加载态）。
    vi.stubGlobal("fetch", vi.fn(async () => {
      throw new TypeError("offline");
    }));
    useAppStore.setState({ info: null, settings: null, loading: false, error: null });
    render(<App />);
    await waitFor(() => expect(screen.getByText("无法连接服务")).toBeInTheDocument());

    // 模拟运行中某个已鉴权请求收到 401：请求层广播 → App 切登录页。
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 })));
    await act(async () => {
      await apiFetch("/api/conversations").catch(() => {});
    });

    await waitFor(() => expect(screen.queryByText("无法连接服务")).toBeNull());
    // TokenGate 的标题（“访问受密码保护”）。
    expect(screen.getByText(/访问受密码保护|Password protected/)).toBeInTheDocument();
  });
});
