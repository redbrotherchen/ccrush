// 「设置 → 服务」的数据层。
//
// 只做三件事：查状态、请后端执行一个动作、把失败原因原样留下。
// **进程控制全在后端**：这里不拼命令行、不认识 pid 文件，动作名也只是转发。
//
// 状态刷新有两个来源，别只留一个：
//   1. 动作完成后后端在响应里带一份新状态（省一次往返，且它一定是最新的）；
//   2. 页面打开时与用户手动点「刷新」时查一次。
// 不做定时轮询：这一页是「用户要动手时才打开」的地方，后台每秒打一次接口只为了
// 一个没人看的徽章，而真需要实时性的场景（服务自己挂了）用户会直接看到页面报错。
import { create } from "zustand";
import { errText } from "../lib/errors";
import {
  fetchServiceLogs,
  fetchServiceStatus,
  runServiceAction,
  type ServiceAction,
} from "../transport/service";
import type { ServiceStatus } from "../transport/types";

interface ServiceState {
  status: ServiceStatus | null;
  /** 查询失败的真正原因：要显示出来，不能当成「没在跑」。 */
  error: string | null;
  loading: boolean;
  /** 正在执行的动作（按钮置灰，避免连点两次 start 打架）。 */
  busy: ServiceAction | null;
  /** 上一次动作的脚本输出，成功后也保留：那是「它到底干了什么」的唯一证据。 */
  lastOutput: string | null;

  load: () => Promise<void>;
  run: (action: ServiceAction) => Promise<boolean>;
  logs: (name: "ccrush" | "crush", lines?: number) => Promise<string[]>;
  setError: (msg: string | null) => void;
}

export const useServiceStore = create<ServiceState>((set, get) => ({
  status: null,
  error: null,
  loading: false,
  busy: null,
  lastOutput: null,

  load: async () => {
    set({ loading: true, error: null });
    try {
      const st = await fetchServiceStatus();
      set({ status: st, loading: false });
    } catch (e) {
      set({ error: errText(e), loading: false });
    }
  },

  run: async (action) => {
    set({ busy: action, error: null });
    try {
      const reply = await runServiceAction(action);
      set({
        // 后端在响应里带状态就采用它；没带（老版本）就保持原样，由调用方再 load。
        status: reply.status ?? get().status,
        lastOutput: reply.output ?? null,
        busy: null,
      });
      return true;
    } catch (e) {
      // 失败后重新查一次：用户最需要知道的不是「失败了」，而是「现在到底什么状态」。
      set({ error: errText(e), busy: null });
      await get().load();
      return false;
    }
  },

  logs: async (name, lines = 200) => {
    try {
      const res = await fetchServiceLogs(name, lines);
      return Array.isArray(res.lines) ? res.lines : [];
    } catch (e) {
      set({ error: errText(e) });
      return [];
    }
  },

  setError: (msg) => set({ error: msg }),
}));
