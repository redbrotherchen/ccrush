// 运行时路径解析。
//
// 部署形态是「挂在网关某个 baseurl 前缀下」，而前缀在构建期未知：
// 后端在返回 index.html 时注入 <base href="…">，所以这里统一以 <base> 为准，
// 前端任何请求都不得硬编码路径。

const TOKEN_KEY = "ccweb-token";

/** 返回去掉尾斜杠的 baseurl 前缀（无前缀时返回空串）。 */
export function runtimeBase(): string {
  const el = document.querySelector("base");
  const href = el?.getAttribute("href") ?? "";
  if (href) {
    try {
      const u = new URL(href, window.location.href);
      return u.pathname.replace(/\/+$/, "");
    } catch {
      // 解析失败则退回按字符串处理
      return href.replace(/\/+$/, "");
    }
  }
  return "";
}

/** 拼一个同源 API 路径。 */
export function apiUrl(path: string): string {
  const p = path.startsWith("/") ? path : `/${path}`;
  return `${runtimeBase()}${p}`;
}

/** 拼 WebSocket 地址（浏览器无法给 WS 设置自定义头，鉴权只能走 query）。
 *  sessionId 为空串表示**系统通道**：只收应用级事件（claude 更新提示），
 *  与会话生命周期无关——没有打开任何对话时也要能连上。 */
export function wsUrl(sessionId: string, token: string): string {
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const query = sessionId ? `?id=${encodeURIComponent(sessionId)}` : "";
  const base = `${proto}//${window.location.host}${runtimeBase()}/ws${query}`;
  if (!token) return base;
  return `${base}${query ? "&" : "?"}token=${encodeURIComponent(token)}`;
}

export function getToken(): string {
  try {
    return localStorage.getItem(TOKEN_KEY) ?? "";
  } catch {
    return "";
  }
}

export function setToken(token: string): void {
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {
    // 隐私模式下 localStorage 不可用，忽略即可（本次会话内仍可用内存值）
  }
}

// ── 鉴权失效的全局广播 ─────────────────────────────────────────────────────
//
// 登录令牌过期 / 被改密码后，后端对所有带鉴权的请求回 401。若只让调用方各自
// catch，界面会「静默」：会话停在旧数据、按钮点了没反应，用户根本不知道要重新
// 登录。所以在请求层统一广播一次，由 App（唯一能盖住整页的地方）切到登录页。

const authExpiredListeners = new Set<() => void>();

/** 订阅「鉴权失效」（请求层收到 401）。返回退订函数。 */
export function onAuthExpired(fn: () => void): () => void {
  authExpiredListeners.add(fn);
  return () => {
    authExpiredListeners.delete(fn);
  };
}

function notifyAuthExpired(): void {
  for (const fn of authExpiredListeners) fn();
}

/** 登录失败的分类错误：401=密码错，409=端口访问未开启，其余看后端原因。 */
export class AccessError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "AccessError";
    this.status = status;
  }
}

/**
 * 用访问密码换登录会话令牌。
 *
 * 密码只在这一次请求里发送；之后所有请求带的是随机会话令牌（服务端只存摘要，
 * 内存里记会话）。这样 localStorage 里即使被读到，也拿不到密码本身。
 * 网络异常会抛出（不是 AccessError），由调用方区分「密码错」和「连不上」。
 */
export async function loginAccess(password: string): Promise<string> {
  const res = await fetch(apiUrl("/api/auth/login"), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password }),
    cache: "no-store",
  });
  const text = await res.text();
  let body: { token?: string; error?: string } | null = null;
  try {
    body = text ? (JSON.parse(text) as { token?: string; error?: string }) : null;
  } catch {
    body = null;
  }
  if (!res.ok) throw new AccessError(res.status, body?.error ?? `HTTP ${res.status}`);
  const token = body?.token ?? "";
  if (!token) throw new AccessError(res.status, "invalid login response");
  return token;
}

/**
 * 带状态码与响应体的请求错误。
 *
 * `message` 仍是后端那句人话（现有调用方都只读它），额外留着 `status` 与解析后的
 * `body`：有些 409 不是失败，而是「要先确认」——例如归档一条还有活在跑的对话，
 * 后端回 `code: "conversation/active"` + 一份 `activity` 清单。只凭 `message`
 * 分辨不出来，前端就只能在「报红字」与「不看后端说了什么」之间二选一。
 */
export class ApiError extends Error {
  readonly status: number;
  readonly body: unknown;

  constructor(status: number, message: string, body: unknown) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.body = body;
  }
}

/**
 * `apiFetch` 的额外选项：`timeoutMs` 是这次请求的硬上限（默认 30 秒）。
 *
 * 为什么必须有：`fetch` 自己没有超时。后端卡住（上游 crush 不回包、进程被
 * 调度饿死、链路半开）时，请求会一直挂着，Promise 永不 settle——界面上就是
 * 「点了没反应 / 一直转圈 / 像失联」。挂住的请求还会一起挂住调用方的 loading
 * 状态，后面的刷新全被它挡住，所以超时要落到每一条请求上。
 */
export interface ApiInit extends RequestInit {
  timeoutMs?: number;
}

/**
 * 默认请求上限：所有接口都在毫秒级回，30 秒已经是很宽的兜底。
 *
 * 曾经因为「切模型在手机上超时」把这里调到 60s（commit 2dd5996）——那是**修错了位置**：
 * 真正的病因是 WebView 发不出 PATCH 的请求体（见下面 degradeUnsupportedMethod），
 * 跟弱网无关，调大超时只会让用户多等 30 秒才看到失败。已改回 30s。
 *
 * 需要更久的调用自己传 `timeoutMs`（例如微信扫码的长轮询要 40s，服务端会挂起约
 * 30s 才返回）。
 */
export const DEFAULT_API_TIMEOUT_MS = 30_000;

/**
 * 把 PATCH 降级成 POST（只对后端同时支持这两种方法的接口）。
 *
 * 为什么必须做：**老 WebKit / X5 内核的 WebView 对 PATCH 的请求体支持有缺陷**，
 * 请求会发出、但 body 送不出去。服务端的表现是 `json.NewDecoder(r.Body).Decode`
 * 一直等到客户端放弃（实测 iPhone 上精确卡 60s / 120s），最后按「请求体格式错误」
 * 回 400。前端看到的只是一次普通超时，用户看到的是「点了没反应，过一会弹个提示」。
 *
 * **PUT 不受影响**：同一台 iPhone 上 `PUT /api/skills/doc` 未做降级时返回
 * `200 dur=25ms`，主题切换（`PUT /api/runtime/theme`）也正常。PUT 一起降级只是
 * 保守冗余，真正失效的方法只有 PATCH。
 *
 * 实测证据（access 日志，2026-12-13）：
 *   access PATCH /api/conversations status=400 dur=1m0.004s ua="iPhone …AppleWebKit/601.1.46"
 * 桌面 Chrome 同一条路径 `status=200 dur=10ms`，所以这不是后端问题。
 *
 * 微信内置浏览器、部分 App WebView 的 UA 里带 `AppleWebKit/601.1.46`（iOS 9 时代的
 * 版本号，一直被沿用），正是这批内核。POST 是表单时代就有的方法，任何内核都正常支持。
 *
 * 只对**确认接受 POST 别名**的接口降级，不能全局降级：像 `/api/schedules` 的 POST
 * 是「新建任务」、PATCH 才是「更新」，无脑换方法会变成建出重复任务（那条单独用
 * `?op=update` 显式分流，见 useScheduleStore）。
 *
 * 名单里每一条都在后端有对应依据（`case http.MethodPut, http.MethodPost` 或
 * `case http.MethodPatch, http.MethodPost`），新增前务必先去后端确认，别照抄。
 */
function degradeUnsupportedMethod(path: string, method: string | undefined): string | undefined {
  const m = (method ?? "").toUpperCase();
  if (m !== "PATCH" && m !== "PUT") return method;
  const aliased = [
    "/api/conversations", // rest.go: case MethodPatch, MethodPost
    "/api/settings", // rest.go: case MethodPut, MethodPost
    "/api/security", // security.go: case MethodPut, MethodPost
    "/api/runtime/theme", // runtime.go handleRuntimeTheme: case MethodPut, MethodPost
    "/api/runtime/config", // runtime.go handleRuntimeConfig: case MethodPut, MethodPost
    "/api/skills/doc", // skills.go handleSkillDoc: case MethodPut, MethodPost
  ];
  return aliased.some((p) => path.startsWith(p)) ? "POST" : method;
}

/** 给调用方用的超时文案，测试与错误分类共用。 */
export const API_TIMEOUT_MESSAGE = "请求超时：后端在限定时间内没有响应";

/** 网络层失败（断开 / 半开 / DNS）的统一文案。 */
export const API_OFFLINE_MESSAGE = "无法连接后端：网络中断或服务未响应";

/**
 * 把调用方的 signal 与超时 signal 合并。
 *
 * `AbortSignal.any` 不是所有运行时都有（老 Safari / jsdom），退化成只用超时
 * signal：调用方那条取消会失效，但超时仍然生效——宁可少一种取消，不能没有上限。
 */
function withTimeout(timeoutMs: number, caller?: AbortSignal | null): AbortSignal {
  const timeout = AbortSignal.timeout(timeoutMs);
  if (!caller) return timeout;
  if (caller.aborted) return caller;
  if (typeof AbortSignal.any === "function") return AbortSignal.any([caller, timeout]);
  return timeout;
}

/** 带鉴权头的 fetch 封装。 */
export async function apiFetch<T>(path: string, init: ApiInit = {}): Promise<T> {
  const token = getToken();
  const { timeoutMs = DEFAULT_API_TIMEOUT_MS, signal: callerSignal, ...rest } = init;
  const headers = new Headers(rest.headers);
  if (token) headers.set("Authorization", `Bearer ${token}`);
  if (rest.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }
  const signal = withTimeout(timeoutMs, callerSignal);
  let res: Response;
  try {
    // method 过一层降级：老 WebView 发不出 PATCH/PUT 的请求体（见 degradeUnsupportedMethod）。
    res = await fetch(apiUrl(path), { ...rest, method: degradeUnsupportedMethod(path, rest.method), headers, signal });
  } catch (e) {
    if (signal.aborted) {
      // 调用方自己取消（切页、新查询覆盖旧的）不该报成后端故障。
      if (callerSignal?.aborted) throw e;
      throw new Error(API_TIMEOUT_MESSAGE);
    }
    throw new Error(API_OFFLINE_MESSAGE);
  }
  const text = await res.text();
  let body: unknown = null;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    body = text;
  }
  if (!res.ok) {
    if (res.status === 401) notifyAuthExpired();
    const msg =
      body && typeof body === "object" && "error" in body
        ? String((body as Record<string, unknown>).error)
        : `HTTP ${res.status}`;
    throw new ApiError(res.status, msg, body);
  }
  return body as T;
}

/**
 * 带鉴权头的原始字节请求（Office 预览用）。
 *
 * 与 apiFetch 的区别只在响应体：那条一律按 JSON 解析，而这里要把 zip 字节原样
 * 交给解析器。错误仍是 JSON（后端 writeErr），所以失败时照样读一次 `error`。
 */
export async function apiFetchBytes(path: string, signal?: AbortSignal): Promise<ArrayBuffer> {
  const token = getToken();
  const headers = new Headers();
  if (token) headers.set("Authorization", `Bearer ${token}`);
  const res = await fetch(apiUrl(path), { headers, signal, cache: "no-store" });
  if (!res.ok) {
    if (res.status === 401) notifyAuthExpired();
    let message = `HTTP ${res.status}`;
    try {
      const body = (await res.json()) as { error?: unknown };
      if (body && typeof body.error === "string" && body.error) message = body.error;
    } catch {
      // 不是 JSON 就用状态码。
    }
    throw new Error(message);
  }
  return res.arrayBuffer();
}

/** 内置终端的 WebSocket 地址（浏览器无法给 WS 设置自定义头，鉴权走 query）。 */
export function terminalWsUrl(cwd: string, cols: number, rows: number, token: string): string {
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const base =
    `${proto}//${window.location.host}${runtimeBase()}/ws/terminal` +
    `?cwd=${encodeURIComponent(cwd)}&cols=${Math.max(2, Math.round(cols))}&rows=${Math.max(1, Math.round(rows))}`;
  return token ? `${base}&token=${encodeURIComponent(token)}` : base;
}

/**
 * 工作区文件的下载地址（文件原样、目录打包成 zip）。
 *
 * 走浏览器原生下载而不是 fetch→blob：NAS 上的文件可能很大，blob 会整份进内存；
 * 而 `<a>` 带不上 Authorization 头，token 只能放 query（与 raw 预览同一条限制）。
 */
export function fsDownloadUrl(cwd: string, path: string): string {
  const token = getToken();
  const base = `${apiUrl("/api/fs/download")}?cwd=${encodeURIComponent(cwd)}&path=${encodeURIComponent(path)}`;
  return token ? `${base}&token=${encodeURIComponent(token)}` : base;
}

/** 图片 / PDF 的 inline 预览地址；token 只能放在 query 里。 */
export function rawFileUrl(cwd: string, path: string): string {
  const token = getToken();
  const base = `${apiUrl("/api/fs/raw")}?cwd=${encodeURIComponent(cwd)}&path=${encodeURIComponent(path)}`;
  return token ? `${base}&token=${encodeURIComponent(token)}` : base;
}
