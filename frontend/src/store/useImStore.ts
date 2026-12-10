// 「设置 → IM消息」的数据层。
//
// 三件事：读已保存的（掩码）配置、把用户填的写回去、**记下哪些字段用户真的改过**。
//
// 第三条是这一层存在的理由。后端返回的是掩码（`****` + 尾四位），保存时把掩码原样
// 回传表示「没改」。所以「用户改了哪个字段」这个信息只在前端有——输入框的值从掩码
// 变成别的任何东西，就说明用户动过它。这里用 `touched` 记录，保存时只提交改动过的
// 字段（其余根本不传），比「整表提交、靠后端比对掩码」更不容易出错，也让
// 「清空某项」与「没动某项」能区分开。
import { create } from "zustand";
import { errText } from "../lib/errors";
import {
  controlImBridge,
  fetchImRuntime,
  fetchImSecurity,
  saveImSecurity,
  type ImChannelKey,
  type ImChannelValues,
  type ImRuntimePayload,
  type ImSecurityPayload,
} from "../transport/security";

/** 一个渠道的就地编辑态：字段 → 当前输入值（可能是掩码，也可能是用户新填的）。 */
export type ImDraft = Record<string, string>;

interface ImState {
  /** 已保存的渠道（全是掩码）。null 表示还没读过。 */
  saved: ImSecurityPayload["channels"] | null;
  /** 存储文件路径，给页面底部那句「存在哪」用。 */
  path: string | null;
  /** 就地编辑态：按渠道存；没展开过的渠道不在这里。 */
  drafts: Partial<Record<ImChannelKey, ImDraft>>;
  /** 用户真正改过的字段：`channel.field`。保存时只提交这些。 */
  touched: Record<string, true>;
  loading: boolean;
  saving: boolean;
  error: string | null;

  /** 桥接运行状态；null 表示还没读过。 */
  runtime: ImRuntimePayload | null;
  /** 启停请求在途，用来禁用按钮避免连点。 */
  toggling: boolean;
  /** 读一次运行状态。 */
  loadRuntime: () => Promise<void>;
  /** 启停桥接。返回是否成功。 */
  toggleBridge: (on: boolean) => Promise<boolean>;

  load: () => Promise<void>;
  /** 打开一个渠道：把已保存的（掩码）值铺进草稿，让「已配置」看得见。 */
  openChannel: (ch: ImChannelKey) => void;
  setField: (ch: ImChannelKey, key: string, value: string) => void;
  /** 保存该渠道改动过的字段。返回是否真的写成功。 */
  saveChannel: (ch: ImChannelKey) => Promise<boolean>;
  /** 这个渠道有没有改动过（决定「保存」按钮是否可点）。 */
  dirty: (ch: ImChannelKey) => boolean;
  setError: (msg: string | null) => void;
}

const draftKey = (ch: ImChannelKey, key: string) => `${ch}.${key}`;

export const useImStore = create<ImState>((set, get) => ({
  saved: null,
  path: null,
  drafts: {},
  touched: {},
  loading: false,
  saving: false,
  error: null,
  runtime: null,
  toggling: false,

  load: async () => {
    set({ loading: true, error: null });
    try {
      const res = await fetchImSecurity();
      set({
        saved: res.channels ?? {},
        path: res.path ?? null,
        loading: false,
      });
    } catch (e) {
      set({ error: errText(e), loading: false });
    }
  },

  openChannel: (ch) => {
    // 已经有草稿就不覆盖：用户展开又收起再展开，填了一半的内容要还在。
    if (get().drafts[ch]) return;
    const savedCh = get().saved?.[ch] ?? {};
    set((s) => ({ drafts: { ...s.drafts, [ch]: { ...savedCh } } }));
  },

  setField: (ch, key, value) => {
    set((s) => ({
      drafts: { ...s.drafts, [ch]: { ...(s.drafts[ch] ?? {}), [key]: value } },
      touched: { ...s.touched, [draftKey(ch, key)]: true },
    }));
  },

  saveChannel: async (ch) => {
    const { drafts, touched } = get();
    const draft = drafts[ch] ?? {};
    const payload: ImChannelValues = {};
    for (const [key, val] of Object.entries(draft)) {
      if (touched[draftKey(ch, key)]) payload[key] = val;
    }
    if (Object.keys(payload).length === 0) return true;

    set({ saving: true, error: null });
    try {
      const res = await saveImSecurity({ [ch]: payload });
      // 保存成功后用后端回的掩码刷新，并把该渠道的 touched 清掉：
      // 输入框里现在应当是新的掩码，再点保存不该重复提交。
      const nextTouched = { ...get().touched };
      for (const key of Object.keys(payload)) delete nextTouched[draftKey(ch, key)];
      set((s) => ({
        saved: res.channels ?? s.saved,
        // 响应没带渠道表时保留现有草稿，别把用户眼前的内容清空。
        drafts: res.channels
          ? { ...s.drafts, [ch]: { ...(res.channels[ch] ?? {}) } }
          : s.drafts,
        touched: nextTouched,
        saving: false,
      }));
      return true;
    } catch (e) {
      set({ error: errText(e), saving: false });
      return false;
    }
  },

  dirty: (ch) => {
    const prefix = `${ch}.`;
    return Object.keys(get().touched).some((k) => k.startsWith(prefix));
  },

  setError: (msg) => set({ error: msg }),

  loadRuntime: async () => {
    try {
      const rt = await fetchImRuntime();
      set({ runtime: rt });
    } catch {
      // 状态读不到不该弹错：桥没起、后端旧版本都可能 5xx。
      // 界面按「未运行」显示即可，用户点启动时会拿到真正的错误。
      set({ runtime: null });
    }
  },

  toggleBridge: async (on) => {
    set({ toggling: true, error: null });
    try {
      const rt = await controlImBridge(on ? "start" : "stop");
      set({ runtime: rt, toggling: false });
      // 只在启动后补读一次。
      //
      // 停止时不读：后端返回的 stop 响应已经是权威的「已停止」，再补读一次
      // 只是竞态——如果那次读先于状态落定返回，就会把 running 覆盖成旧值，
      // 界面显示「还在跑」而实际已停。启动时补读是为了拿准 sessions 计数，
      // 且此时覆盖成 true 与用户刚点的动作一致，不会误导。
      if (on) void get().loadRuntime();
      return true;
    } catch (e) {
      set({ error: errText(e), toggling: false });
      return false;
    }
  },
}));
