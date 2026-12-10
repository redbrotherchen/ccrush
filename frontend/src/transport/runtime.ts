// 「设置 → CLI（配置写入）」与「设置 → 运行时」的调用层。
//
// 与 /api/settings 的分界：那边是「表单整体提交」，这边是**逐项读写**——一个
// 开关一个请求、一个配置键一个请求。失败只影响那一行，界面可以逐行说清哪一项
// 没保存成功，而不是整页报红。

import { apiFetch } from "../lib/runtime";
import type { RuntimeConfigPayload, RuntimePayload } from "./types";

/** 读运行时全貌（MCP / 技能 / LSP / 主题 / 权限）。 */
export function fetchRuntime(): Promise<RuntimePayload> {
  return apiFetch<RuntimePayload>("/api/runtime");
}

/** 开关一个 MCP 服务器。 */
export function setRuntimeMcp(name: string, enabled: boolean): Promise<unknown> {
  return apiFetch("/api/runtime/mcp", {
    method: "POST",
    body: JSON.stringify({ name, enabled }),
  });
}

/** 开关一个技能。 */
export function setRuntimeSkill(name: string, enabled: boolean): Promise<unknown> {
  return apiFetch("/api/runtime/skills", {
    method: "POST",
    body: JSON.stringify({ name, enabled }),
  });
}

/**
 * 为某个路径探测并启动匹配的 LSP。
 *
 * 上游没有「启动某一个」的端点：它按 path 自己挑。没有匹配的 LSP 时回 200 但
 * 什么都不会发生——所以调用方要重新拉一次列表，别假设成功了。
 */
export function startLsps(path?: string): Promise<unknown> {
  return apiFetch("/api/runtime/lsps/start", {
    method: "POST",
    body: JSON.stringify({ path: path ?? "" }),
  });
}

/** 停止工作区的**全部** LSP（上游没有按名字停单个的端点）。 */
export function stopLsps(): Promise<unknown> {
  return apiFetch("/api/runtime/lsps/stop", { method: "POST" });
}

/** 保存宿主主题。传 null 表示清除。字符串会被后端拒绝（上游不认）。 */
export function saveTheme(theme: unknown): Promise<unknown> {
  return apiFetch("/api/runtime/theme", {
    method: "PUT",
    body: JSON.stringify({ theme: theme ?? null }),
  });
}

/** 切换权限模式（走独立端点，不经过设置表单的整体提交）。 */
export function savePermissionMode(mode: string): Promise<{ mode?: string }> {
  return apiFetch("/api/runtime/permission", {
    method: "POST",
    body: JSON.stringify({ mode }),
  });
}

/** 读白名单配置键的当前值。scope 0 = 全局，1 = 工作区。 */
export function fetchRuntimeConfig(scope: number): Promise<RuntimeConfigPayload> {
  return apiFetch<RuntimeConfigPayload>(`/api/runtime/config?scope=${scope}`);
}

/**
 * 写一个配置键。
 *
 * 值不做类型转换：后端会按白名单里的 kind 校验，类型不对直接 400。前端把
 * 用户输入原样交上来（数字输入框给字符串时先转），让后端做唯一一次判断。
 */
export function saveRuntimeConfig(scope: number, key: string, value: unknown): Promise<unknown> {
  return apiFetch("/api/runtime/config", {
    method: "PUT",
    body: JSON.stringify({ scope, key, value }),
  });
}

/**
 * 删除一个配置键。
 *
 * 删除优于写空值：写 "" 会在文件里留下 `key: ""`，下次读还要额外判空。
 */
export function clearRuntimeConfig(scope: number, key: string): Promise<unknown> {
  return apiFetch(`/api/runtime/config?scope=${scope}&key=${encodeURIComponent(key)}`, {
    method: "DELETE",
  });
}
