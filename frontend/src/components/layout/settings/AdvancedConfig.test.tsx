import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { AdvancedConfig } from "./AdvancedConfig";

type Row = { key: string; kind: "number" | "bool" | "string"; choices?: string[]; value: unknown };
type Handler = (method: string, path: string, body: unknown) => { status?: number; body: unknown };

/** 拦 fetch，返回调用记录。路径里的 base 前缀会被剥掉便于断言。 */
function stubFetch(handler: Handler) {
  const calls: { method: string; path: string; body: unknown }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const path = String(url).replace(/^.*\/api/, "/api");
      const method = (init?.method ?? "GET").toUpperCase();
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      calls.push({ method, path, body });
      const res = handler(method, path, body);
      return new Response(JSON.stringify(res.body), {
        status: res.status ?? 200,
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
  return calls;
}

const ROWS: Row[] = [
  { key: "options.request_timeout", kind: "number", value: 600 },
  { key: "options.disable_metrics", kind: "bool", value: false },
  { key: "options.tui.scrollbar", kind: "string", choices: ["default", "always", "never"], value: "default" },
  { key: "options.initialize_as", kind: "string", value: "AGENTS.md" },
  { key: "options.extra_key", kind: "number", value: null as unknown },
];

describe("设置 → CLI → 配置写入", () => {
  beforeEach(() => {
    localStorage.clear();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("按后端白名单渲染每一行，未命名的键用键名兜底", async () => {
    stubFetch(() => ({ body: { scope: 1, keys: ROWS } }));
    render(<AdvancedConfig />);
    expect(await screen.findByText("请求超时（秒）")).toBeInTheDocument();
    expect(screen.getByText("关闭使用统计")).toBeInTheDocument();
    expect(screen.getByText("滚动条")).toBeInTheDocument();
    expect(screen.getByText("初始化文件名")).toBeInTheDocument();
    // 后端新增、前端还没写说明的键也要显示出来（用键名当标题）。
    // 标题与下方那行小字（键路径）都会是同一个串，所以用 getAllByText。
    expect(screen.getAllByText("options.extra_key").length).toBeGreaterThan(0);
    // 当前值回填到控件里。
    expect(screen.getByLabelText("请求超时（秒）")).toHaveValue(600);
  });

  it("默认 scope 是工作区（1），可切到全局（0）并触发重拉", async () => {
    const calls = stubFetch(() => ({ body: { scope: 1, keys: ROWS } }));
    render(<AdvancedConfig />);
    await screen.findByText("请求超时（秒）");
    expect(calls[0].path).toBe("/api/runtime/config?scope=1");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "全局" }));
    });
    await waitFor(() => expect(calls.some((c) => c.path === "/api/runtime/config?scope=0")).toBe(true));
  });

  it("改数字后保存，按 scope+key+value 提交并重拉", async () => {
    // PUT 会被 `apiFetch` 降级成 POST（`degradeUnsupportedMethod`：老 WebView 发不出
    // PATCH/PUT 的请求体，`/api/runtime/config` 在后端同时接受这两种方法）。
    const calls = stubFetch((method) =>
      method === "POST"
        ? { body: { scope: 1, key: "options.request_timeout", value: 1200 } }
        : { body: { scope: 1, keys: ROWS } },
    );
    render(<AdvancedConfig />);
    const input = await screen.findByLabelText("请求超时（秒）");
    await act(async () => {
      fireEvent.change(input, { target: { value: "1200" } });
    });
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: "保存" })[0]);
    });
    const put = calls.find((c) => c.method === "POST");
    expect(put?.path).toBe("/api/runtime/config");
    expect(put?.body).toEqual({ scope: 1, key: "options.request_timeout", value: 1200 });
    // 保存后必须重新拉一次：上游对非法值静默丢弃，只看我们的 200 会假装成功。
    await waitFor(() => expect(calls.filter((c) => c.method === "GET").length).toBeGreaterThan(1));
  });

  it("数字框里填非数字时不发请求，只提示", async () => {
    const calls = stubFetch(() => ({ body: { scope: 1, keys: ROWS } }));
    render(<AdvancedConfig />);
    const input = await screen.findByLabelText("请求超时（秒）");
    await act(async () => {
      fireEvent.change(input, { target: { value: "abc" } });
    });
    // type=number 的输入框在 jsdom 里会把非法值清成空串，两种都只该提示不提交。
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: "保存" })[0]);
    });
    expect(calls.some((c) => c.method === "POST")).toBe(false);
    expect(screen.getByText(/请先填写内容|这一项需要数字/)).toBeInTheDocument();
  });

  it("清除走 DELETE，不在文件里留空值", async () => {
    const calls = stubFetch((method) =>
      method === "DELETE" ? { body: { scope: 1, key: "options.request_timeout", removed: true } } : { body: { scope: 1, keys: ROWS } },
    );
    render(<AdvancedConfig />);
    await screen.findByText("请求超时（秒）");
    const clears = screen.getAllByRole("button", { name: "清除" });
    await act(async () => {
      fireEvent.click(clears[0]);
    });
    const del = calls.find((c) => c.method === "DELETE");
    expect(del?.path).toBe("/api/runtime/config?scope=1&key=options.request_timeout");
  });

  it("值本来就是空的键，清除按钮禁用", async () => {
    stubFetch(() => ({ body: { scope: 1, keys: ROWS } }));
    render(<AdvancedConfig />);
    // options.extra_key 的 value 是 null → 它那一行的「清除」不可点。
    // 行顺序与 ROWS 一致，所以它对应最后一个「清除」按钮。
    const clears = await screen.findAllByRole("button", { name: "清除" });
    expect(clears[clears.length - 1]).toBeDisabled();
    // 有值的那些行可以清除。
    expect(clears[0]).toBeEnabled();
  });

  it("保存失败时把后端原因显示出来", async () => {
    stubFetch((method) =>
      method === "POST"
        ? { status: 502, body: { error: "保存失败：crush server 不可达" } }
        : { body: { scope: 1, keys: ROWS } },
    );
    render(<AdvancedConfig />);
    const input = await screen.findByLabelText("请求超时（秒）");
    await act(async () => {
      fireEvent.change(input, { target: { value: "900" } });
    });
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: "保存" })[0]);
    });
    expect(await screen.findByText(/保存失败：crush server 不可达/)).toBeInTheDocument();
  });

  it("读取失败时不把空表当成「没有可写项」", async () => {
    stubFetch(() => ({ status: 503, body: { error: "读不到工作区" } }));
    render(<AdvancedConfig />);
    expect(await screen.findByText(/读取配置失败：读不到工作区/)).toBeInTheDocument();
  });

  it("布尔键给的是开关而不是文本框", async () => {
    stubFetch(() => ({ body: { scope: 1, keys: ROWS } }));
    render(<AdvancedConfig />);
    await screen.findByText("关闭使用统计");
    expect(screen.getByRole("button", { name: "关闭使用统计" })).toBeInTheDocument();
  });
});
