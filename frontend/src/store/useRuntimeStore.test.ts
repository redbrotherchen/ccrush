import { afterEach, describe, expect, it, vi } from "vitest";
import { useRuntimeStore } from "./useRuntimeStore";
import type { RuntimePayload } from "../transport/types";

const PAYLOAD: RuntimePayload = {
  workspace: "/work",
  workspace_id: "ws-1",
  permission_mode: "default",
  lsps: [],
  theme: null,
  mcp: [
    { name: "a", state: "connected", tool_count: 1, channel: false, disabled: false },
    { name: "b", state: "connected", tool_count: 1, channel: false, disabled: false },
  ],
  skills: [{ name: "s1", description: "", source: "system", disabled: false }],
};

type Handler = (method: string, path: string, body: unknown) => { status?: number; body: unknown };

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

function reset() {
  useRuntimeStore.setState({ data: null, error: null, loading: false, busy: null });
}

describe("useRuntimeStore", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    reset();
  });

  it("load 把后端的部分失败也带进 error", async () => {
    stubFetch(() => ({ body: { ...PAYLOAD, error: "部分数据读取失败：lsp" } }));
    await useRuntimeStore.getState().load();
    const s = useRuntimeStore.getState();
    expect(s.data?.mcp).toHaveLength(2);
    expect(s.error).toBe("部分数据读取失败：lsp");
  });

  it("toggleMcp 先乐观翻转再重拉", async () => {
    const calls = stubFetch((method, path) =>
      method === "POST" && path === "/api/runtime/mcp"
        ? { body: { name: "a", enabled: false } }
        : { body: PAYLOAD },
    );
    useRuntimeStore.setState({ data: PAYLOAD });
    const ok = await useRuntimeStore.getState().toggleMcp("a", false);
    expect(ok).toBe(true);
    const post = calls.find((c) => c.method === "POST");
    expect(post?.body).toEqual({ name: "a", enabled: false });
    // 写完必须重拉：上游对非法值静默丢弃，本地乐观值不是真相。
    expect(calls.filter((c) => c.method === "GET").length).toBe(1);
    expect(useRuntimeStore.getState().busy).toBeNull();
  });

  it("toggleMcp 失败时把名字写进错误并用后端真值覆盖乐观值", async () => {
    stubFetch((method) =>
      method === "POST" ? { status: 502, body: { error: "crush server 不可达" } } : { body: PAYLOAD },
    );
    useRuntimeStore.setState({ data: PAYLOAD });
    const ok = await useRuntimeStore.getState().toggleMcp("a", false);
    expect(ok).toBe(false);
    const s = useRuntimeStore.getState();
    expect(s.error).toContain("MCP「a」保存失败");
    expect(s.error).toContain("crush server 不可达");
    // 重拉回来的真值把乐观改回原样。
    expect(s.data?.mcp[0].disabled).toBe(false);
  });

  it("toggleSkill 打 /api/runtime/skills 并带 {name, enabled}", async () => {
    const calls = stubFetch((method, path) =>
      method === "POST" && path === "/api/runtime/skills" ? { body: {} } : { body: PAYLOAD },
    );
    useRuntimeStore.setState({ data: PAYLOAD });
    await useRuntimeStore.getState().toggleSkill("s1", false);
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "s1", enabled: false });
  });

  it("startLsp / stopLsp 分别打 start 与 stop", async () => {
    const calls = stubFetch(() => ({ body: PAYLOAD }));
    useRuntimeStore.setState({ data: PAYLOAD });
    await useRuntimeStore.getState().startLsp("/work");
    await useRuntimeStore.getState().stopLsp();
    const posts = calls.filter((c) => c.method === "POST").map((c) => c.path);
    expect(posts).toContain("/api/runtime/lsps/start");
    expect(posts).toContain("/api/runtime/lsps/stop");
    expect(calls.find((c) => c.path === "/api/runtime/lsps/start")?.body).toEqual({ path: "/work" });
  });

  it("setPermission 采用后端归一化后的 mode", async () => {
    stubFetch((_method, path) =>
      path === "/api/runtime/permission" ? { body: { mode: "bypassPermissions" } } : { body: PAYLOAD },
    );
    useRuntimeStore.setState({ data: PAYLOAD });
    const ok = await useRuntimeStore.getState().setPermission("yolo");
    expect(ok).toBe(true);
    expect(useRuntimeStore.getState().data?.permission_mode).toBe("bypassPermissions");
  });

  it("load 抛错时把原因留下，不清空已有数据", async () => {
    useRuntimeStore.setState({ data: PAYLOAD });
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "读不到工作区" }), { status: 503 })));
    await useRuntimeStore.getState().load();
    const s = useRuntimeStore.getState();
    expect(s.error).toContain("读不到工作区");
    expect(s.data?.mcp).toHaveLength(2);
  });
});
