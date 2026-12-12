import { describe, expect, it, beforeEach, afterEach, vi } from "vitest";
import {
  API_OFFLINE_MESSAGE,
  API_TIMEOUT_MESSAGE,
  AccessError,
  ApiError,
  apiFetch,
  apiUrl,
  getToken,
  loginAccess,
  onAuthExpired,
  runtimeBase,
  setToken,
  wsUrl,
} from "./runtime";

function setBase(href: string | null) {
  document.head.querySelectorAll("base").forEach((b) => b.remove());
  if (href !== null) {
    const el = document.createElement("base");
    el.setAttribute("href", href);
    document.head.appendChild(el);
  }
}

describe("runtimeBase", () => {
  afterEach(() => setBase(null));

  it("从 <base> 读取前缀并去掉尾斜杠", () => {
    setBase("/app/ccweb/");
    expect(runtimeBase()).toBe("/app/ccweb");
  });

  it("没有 <base> 时为空（根路径部署）", () => {
    setBase(null);
    expect(runtimeBase()).toBe("");
  });

  it("apiUrl 拼在 base 之后", () => {
    setBase("/app/ccweb/");
    expect(apiUrl("/api/info")).toBe("/app/ccweb/api/info");
    expect(apiUrl("api/info")).toBe("/app/ccweb/api/info");
  });
});

describe("wsUrl", () => {
  afterEach(() => setBase(null));

  it("带上 base、会话 id 与令牌", () => {
    setBase("/app/ccweb/");
    const u = wsUrl("sess 1", "tok&x");
    expect(u).toContain("ws://localhost:3000/app/ccweb/ws?id=sess%201");
    expect(u).toContain("token=tok%26x");
  });

  it("无令牌时不带 token 参数", () => {
    setBase(null);
    expect(wsUrl("s", "")).not.toContain("token=");
  });

  it("会话 id 为空时是系统通道：不带 id，令牌用 ? 起头", () => {
    setBase("/app/ccweb/");
    expect(wsUrl("", "tok")).toBe("ws://localhost:3000/app/ccweb/ws?token=tok");
    expect(wsUrl("", "")).toBe("ws://localhost:3000/app/ccweb/ws");
  });
});

describe("token 存储", () => {
  beforeEach(() => localStorage.clear());

  it("可写入与读取", () => {
    setToken("abc");
    expect(getToken()).toBe("abc");
  });

  it("空串等于清除", () => {
    setToken("abc");
    setToken("");
    expect(getToken()).toBe("");
  });
});

describe("loginAccess", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    setBase(null);
  });

  it("POST 密码换会话令牌，不带 Authorization", async () => {
    setBase(null);
    const fetchMock = vi.fn(async () =>
      new Response(JSON.stringify({ token: "sess-token" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await expect(loginAccess("p@ss")).resolves.toBe("sess-token");
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("/api/auth/login");
    expect(init.method).toBe("POST");
    expect(JSON.parse(String(init.body))).toEqual({ password: "p@ss" });
    expect((init.headers as Record<string, string>).Authorization).toBeUndefined();
  });

  it("401 抛 AccessError，携带后端原因", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "密码不正确" }), { status: 401 })),
    );
    await expect(loginAccess("wrong")).rejects.toMatchObject({ status: 401, message: "密码不正确" });
    await expect(loginAccess("wrong")).rejects.toBeInstanceOf(AccessError);
  });

  it("409（端口访问未开启）同样带状态码", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "端口访问未开启" }), { status: 409 })),
    );
    await expect(loginAccess("x")).rejects.toMatchObject({ status: 409 });
  });
});

// 后端卡住（上游不回包 / 链路半开）时 fetch 自己永远不会 settle：请求挂在
// 那里，调用方的 loading 也就永远收不回来——界面上就是「点了没反应」。
// 这一组钉住 apiFetch 的兜底：超时必须有结论，而且不能把超时说成「后端崩了」。
describe("apiFetch 的超时与断线", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    setBase(null);
  });

  it("超时后抛超时文案，而不是一直挂着", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, init: RequestInit) =>
          new Promise((_resolve, reject) => {
            init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
          }),
      ),
    );
    await expect(apiFetch("/api/info", { timeoutMs: 10 })).rejects.toThrow(API_TIMEOUT_MESSAGE);
  });

  it("网络断开的失败翻成一句人话", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        throw new TypeError("Failed to fetch");
      }),
    );
    await expect(apiFetch("/api/info")).rejects.toThrow(API_OFFLINE_MESSAGE);
  });

  it("调用方自己取消时不冒充后端故障", async () => {
    setBase(null);
    const controller = new AbortController();
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, init: RequestInit) =>
          new Promise((_resolve, reject) => {
            init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
          }),
      ),
    );
    const pending = apiFetch("/api/fs/search", { signal: controller.signal });
    controller.abort();
    await expect(pending).rejects.toThrow("aborted");
  });

  it("正常响应仍然按 JSON 返回", async () => {
    setBase(null);
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ ok: true }), { status: 200 })));
    await expect(apiFetch<{ ok: boolean }>("/api/health")).resolves.toEqual({ ok: true });
  });
});

// 运行中登录态失效：任何已鉴权请求回 401 都要广播一次，让 App 切到登录页，
// 而不是停在旧数据上「静默」失败（用户根本不知道要重新登录）。
describe("apiFetch 的 401 广播（运行中登录态失效）", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    setBase(null);
  });

  it("401 触发 onAuthExpired", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 })),
    );
    const fired = vi.fn();
    const off = onAuthExpired(fired);
    try {
      await expect(apiFetch("/api/conversations")).rejects.toBeInstanceOf(ApiError);
      expect(fired).toHaveBeenCalledTimes(1);
    } finally {
      off();
    }
  });

  it("非 401 的失败不广播（后端报错不是登录失效）", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "boom" }), { status: 500 })),
    );
    const fired = vi.fn();
    const off = onAuthExpired(fired);
    try {
      await expect(apiFetch("/api/conversations")).rejects.toBeInstanceOf(ApiError);
      expect(fired).not.toHaveBeenCalled();
    } finally {
      off();
    }
  });

  it("退订后不再收到广播", async () => {
    setBase(null);
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ error: "unauthorized" }), { status: 401 })),
    );
    const fired = vi.fn();
    const off = onAuthExpired(fired);
    off();
    await expect(apiFetch("/api/info")).rejects.toBeInstanceOf(ApiError);
    expect(fired).not.toHaveBeenCalled();
  });
});
