// 「设置 → IM消息」的接口层与数据层行为。
//
// 重点不在「渲染出几个输入框」，而在两条容易写错、错了又很难发现的规则：
//  1. 保存只提交**用户真改过**的字段（掩码回传表示没改，整表提交会把凭据写坏）；
//  2. 保存成功后草稿要换成后端回的新掩码，且 touched 清空，避免重复提交。
import { beforeEach, describe, expect, it, vi } from "vitest";

const apiFetch = vi.fn();

vi.mock("../lib/runtime", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/runtime")>();
  return { ...actual, apiFetch: (...args: never[]) => apiFetch(...args) };
});

const { useImStore } = await import("./useImStore");

function reset() {
  apiFetch.mockReset();
  apiFetch.mockResolvedValue({ channels: {}, path: "/data/.security.json" });
  useImStore.setState({
    saved: null,
    path: null,
    drafts: {},
    touched: {},
    loading: false,
    saving: false,
    error: null,
    runtime: null,
    toggling: false,
  });
}

describe("IM 凭据", () => {
  beforeEach(reset);

  it("load 把掩码配置与路径落进 state", async () => {
    apiFetch.mockResolvedValueOnce({
      channels: { weixin: { token: "****abcd" } },
      path: "/data/.security.json",
    });
    await useImStore.getState().load();

    const s = useImStore.getState();
    expect(s.saved?.weixin?.token).toBe("****abcd");
    expect(s.path).toBe("/data/.security.json");
    expect(s.error).toBeNull();
  });

  it("load 失败时留下原因，不假装成功", async () => {
    apiFetch.mockRejectedValueOnce(new Error("网络断了"));
    await useImStore.getState().load();

    const s = useImStore.getState();
    expect(s.error).toContain("网络断了");
    expect(s.saved).toBeNull();
  });

  it("展开渠道时把已保存的掩码铺进草稿，收起再展开不覆盖已填内容", () => {
    useImStore.setState({ saved: { weixin: { token: "****abcd" } } });
    const st = useImStore.getState();

    st.openChannel("weixin");
    expect(useImStore.getState().drafts.weixin?.token).toBe("****abcd");

    // 用户改了一半，收起再展开（openChannel 幂等）
    st.setField("weixin", "token", "half-typed");
    st.openChannel("weixin");
    expect(useImStore.getState().drafts.weixin?.token).toBe("half-typed");
  });

  // 这条是整页最关键的约束：未改动的字段不能出现在请求体里。
  it("保存只提交改动过的字段", async () => {
    useImStore.setState({
      saved: { weixin: { token: "****abcd", baseUrl: "https://a" } },
      drafts: { weixin: { token: "****abcd", baseUrl: "https://a" } },
    });
    const st = useImStore.getState();
    st.openChannel("weixin");
    st.setField("weixin", "baseUrl", "https://b");

    apiFetch.mockResolvedValueOnce({ ok: true, channels: { weixin: { token: "****abcd", baseUrl: "****s://b" } } });
    const ok = await useImStore.getState().saveChannel("weixin");

    expect(ok).toBe(true);
    const [path, init] = apiFetch.mock.calls.at(-1) as [string, RequestInit];
    expect(path).toBe("/api/security");
    expect(init.method).toBe("PUT");
    // 只带 baseUrl，token 绝不能出现（掩码值也不该重复提交）
    expect(JSON.parse(String(init.body))).toEqual({ weixin: { baseUrl: "https://b" } });
  });

  it("没有改动时不发请求，直接算成功", async () => {
    useImStore.setState({ drafts: { feishu: { appId: "x" } }, touched: {} });
    const ok = await useImStore.getState().saveChannel("feishu");

    expect(ok).toBe(true);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it("保存成功后草稿换成后端回的新掩码，touched 清空", async () => {
    useImStore.setState({ drafts: { qqbot: { appSecret: "real-new" } }, touched: { "qqbot.appSecret": true } });
    apiFetch.mockResolvedValueOnce({ ok: true, channels: { qqbot: { appSecret: "****-new" } } });

    await useImStore.getState().saveChannel("qqbot");
    const s = useImStore.getState();
    expect(s.drafts.qqbot?.appSecret).toBe("****-new");
    expect(s.dirty("qqbot")).toBe(false);
  });

  it("保存失败时保住草稿，用户不必重填", async () => {
    useImStore.setState({ drafts: { wecom: { token: "typed" } }, touched: { "wecom.token": true } });
    apiFetch.mockRejectedValueOnce(new Error("写盘失败"));

    const ok = await useImStore.getState().saveChannel("wecom");
    expect(ok).toBe(false);
    expect(useImStore.getState().drafts.wecom?.token).toBe("typed");
    expect(useImStore.getState().error).toContain("写盘失败");
    // 没保存成功，改动标记要留着，「有未保存的改动」才能继续提示
    expect(useImStore.getState().dirty("wecom")).toBe(true);
  });

  it("不同渠道的改动互不干扰", () => {
    const st = useImStore.getState();
    st.setField("feishu", "appId", "a");
    st.setField("qqbot", "appId", "b");

    expect(useImStore.getState().dirty("feishu")).toBe(true);
    expect(useImStore.getState().dirty("qqbot")).toBe(true);
    expect(useImStore.getState().dirty("wecom")).toBe(false);
  });
});

// ---- 桥接运行状态 ----
//
// 这一段测的是「界面能不能如实说出通没通」。比凭据更容易出错：
// 凭据错了只是存不上，状态错了会让用户以为链路是好的或坏的。
describe("IM 运行状态", () => {
  beforeEach(reset);

  it("loadRuntime 把状态落进 state", async () => {
    apiFetch.mockResolvedValueOnce({
      running: true,
      channels: [
        { channel: "weixin", reply_ready: true, active: true },
        { channel: "feishu", reply_ready: false, active: true },
      ],
      pending: 2,
      sessions: { weixin: 3 },
      path: "/data/.im-sessions.json",
    });

    await useImStore.getState().loadRuntime();

    const rt = useImStore.getState().runtime;
    expect(rt?.running).toBe(true);
    expect(rt?.channels).toHaveLength(2);
    expect(rt?.pending).toBe(2);
    expect(rt?.sessions.weixin).toBe(3);
    // 请求路径要对：写错路径会静默 404，界面永远显示「未运行」。
    expect(apiFetch).toHaveBeenCalledWith("/api/im/status");
  });

  it("状态读不到时不抛错，runtime 置空", async () => {
    apiFetch.mockRejectedValueOnce(new Error("503"));
    await useImStore.getState().loadRuntime();
    expect(useImStore.getState().runtime).toBeNull();
    // 关键：不该污染 error。这一屏的主要错误通道留给凭据保存失败，
    // 否则后端旧版本会让页面一打开就是红的。
    expect(useImStore.getState().error).toBeNull();
  });

  it("toggleBridge(start) 用 POST 打 /api/im/start", async () => {
    apiFetch.mockResolvedValue({
      running: true,
      channels: [],
      pending: 0,
      sessions: {},
    });
    const ok = await useImStore.getState().toggleBridge(true);
    expect(ok).toBe(true);
    expect(apiFetch).toHaveBeenCalledWith("/api/im/start", { method: "POST" });
    expect(useImStore.getState().runtime?.running).toBe(true);
    expect(useImStore.getState().toggling).toBe(false);
  });

  it("toggleBridge(stop) 用 POST 打 /api/im/stop", async () => {
    apiFetch.mockResolvedValue({
      running: false,
      channels: [],
      pending: 0,
      sessions: {},
    });
    const ok = await useImStore.getState().toggleBridge(false);
    expect(ok).toBe(true);
    expect(apiFetch).toHaveBeenCalledWith("/api/im/stop", { method: "POST" });
    expect(useImStore.getState().runtime?.running).toBe(false);
  });

  it("toggleBridge 失败时记错误并复位 toggling", async () => {
    apiFetch.mockRejectedValueOnce(new Error("boom"));
    const ok = await useImStore.getState().toggleBridge(true);
    expect(ok).toBe(false);
    expect(useImStore.getState().error).toBeTruthy();
    // toggling 必须复位，否则按钮永久禁用，用户只能刷新页面。
    expect(useImStore.getState().toggling).toBe(false);
  });

  it("启动成功后顺手重读状态", async () => {
    apiFetch.mockResolvedValueOnce({
      running: true,
      channels: [],
      pending: 0,
      sessions: {},
    });
    apiFetch.mockResolvedValueOnce({
      running: true,
      channels: [],
      pending: 0,
      sessions: { weixin: 1 },
    });

    await useImStore.getState().toggleBridge(true);
    // 让 loadRuntime 的 promise 有机会跑完。
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();

    expect(apiFetch).toHaveBeenCalledWith("/api/im/status");
    expect(useImStore.getState().runtime?.sessions.weixin).toBe(1);
  });

  it("stop 之后不再补读状态（避免把 running 覆盖回旧值）", async () => {
    apiFetch.mockResolvedValue({
      running: false,
      channels: [],
      pending: 0,
      sessions: {},
    });
    await useImStore.getState().toggleBridge(false);
    await Promise.resolve();
    await Promise.resolve();

    // 只有一次调用：POST /api/im/stop。补读会引入竞态，已刻意去掉。
    expect(apiFetch.mock.calls).toHaveLength(1);
    expect(useImStore.getState().runtime?.running).toBe(false);
  });
});
