// 「设置 → 运行时」的数据层：MCP / 技能 / LSP / 权限模式。
//
// 状态刷新只有两个来源：打开页面时拉一次、每次写操作后重拉一次。不做定时轮询
// ——这一页是「用户要动手时才打开」的地方，MCP 的连接状态变化本来也只在启动
// 与用户操作时发生。
//
// 写操作一律「先乐观改本地、再重拉」：开关是即时反馈的控件，等一个往返才翻转
// 会让人觉得没点上；重拉拿到真相后覆盖，写失败则由 error 说清哪一项没成。

import { create } from "zustand";
import { errText } from "../lib/errors";
import {
  fetchRuntime,
  savePermissionMode,
  setRuntimeMcp,
  setRuntimeSkill,
  startLsps,
  stopLsps,
} from "../transport/runtime";
import type { RuntimeMcp, RuntimePayload, RuntimeSkill } from "../transport/types";

interface RuntimeState {
  data: RuntimePayload | null;
  /** 查询失败的真正原因：要显示出来，不能当成「什么都没有」。 */
  error: string | null;
  loading: boolean;
  /** 正在写的那一项（`mcp:名字` / `skill:名字` / `lsp` / `permission`），按钮据此置灰。 */
  busy: string | null;

  load: () => Promise<void>;
  toggleMcp: (name: string, enabled: boolean) => Promise<boolean>;
  toggleSkill: (name: string, enabled: boolean) => Promise<boolean>;
  startLsp: (path?: string) => Promise<boolean>;
  stopLsp: () => Promise<boolean>;
  setPermission: (mode: string) => Promise<boolean>;
  setError: (msg: string | null) => void;
}

/** 就地翻转一行，等重拉回来再被真值覆盖。 */
function patchMcp(list: RuntimeMcp[], name: string, enabled: boolean): RuntimeMcp[] {
  return list.map((m) => (m.name === name ? { ...m, disabled: !enabled } : m));
}

function patchSkill(list: RuntimeSkill[], name: string, enabled: boolean): RuntimeSkill[] {
  return list.map((s) => (s.name === name ? { ...s, disabled: !enabled } : s));
}

export const useRuntimeStore = create<RuntimeState>((set, get) => ({
  data: null,
  error: null,
  loading: false,
  busy: null,

  load: async () => {
    set({ loading: true, error: null });
    try {
      const data = await fetchRuntime();
      // 后端会把「部分数据没读到」放在 error 里，这时不能当成全部为空显示。
      set({ data, error: data.error ?? null, loading: false });
    } catch (e) {
      set({ error: errText(e), loading: false });
    }
  },

  toggleMcp: async (name, enabled) => {
    set({ busy: `mcp:${name}`, error: null });
    const cur = get().data;
    if (cur) set({ data: { ...cur, mcp: patchMcp(cur.mcp, name, enabled) } });
    try {
      await setRuntimeMcp(name, enabled);
      set({ busy: null });
      await get().load();
      return true;
    } catch (e) {
      // 先重拉（拿真相），**再**写错误文案：load() 会把 error 清成后端的值，
      // 顺序反了的话那句「哪一项没保存成功」立刻被冲掉，用户只看得到状态复原。
      set({ busy: null });
      await get().load();
      set({ error: `MCP「${name}」保存失败：${errText(e)}` });
      return false;
    }
  },

  toggleSkill: async (name, enabled) => {
    set({ busy: `skill:${name}`, error: null });
    const cur = get().data;
    if (cur) set({ data: { ...cur, skills: patchSkill(cur.skills, name, enabled) } });
    try {
      await setRuntimeSkill(name, enabled);
      set({ busy: null });
      await get().load();
      return true;
    } catch (e) {
      set({ busy: null });
      await get().load();
      set({ error: `技能「${name}」保存失败：${errText(e)}` });
      return false;
    }
  },

  startLsp: async (path) => {
    set({ busy: "lsps", error: null });
    try {
      await startLsps(path);
      set({ busy: null });
      await get().load();
      return true;
    } catch (e) {
      set({ error: `启动 LSP 失败：${errText(e)}`, busy: null });
      return false;
    }
  },

  stopLsp: async () => {
    set({ busy: "lsps", error: null });
    try {
      await stopLsps();
      set({ busy: null });
      await get().load();
      return true;
    } catch (e) {
      set({ error: `停止 LSP 失败：${errText(e)}`, busy: null });
      return false;
    }
  },

  setPermission: async (mode) => {
    set({ busy: "permission", error: null });
    try {
      const reply = await savePermissionMode(mode);
      const cur = get().data;
      // 回包里的 mode 是后端归一化之后的真值，比请求值更可信。
      if (cur && reply?.mode) set({ data: { ...cur, permission_mode: reply.mode } });
      set({ busy: null });
      return true;
    } catch (e) {
      set({ error: `切换权限模式失败：${errText(e)}`, busy: null });
      return false;
    }
  },

  setError: (msg) => set({ error: msg }),
}));
