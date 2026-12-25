// 「设置 → CLI → 配置写入」：把 crush 配置里的单个键直接写进配置文件。
//
// 为什么需要它：crush 的很多行为（请求超时、后台任务数、滚动条、提交信息署名）
// 只存在配置文件里，界面上原先没有任何入口——用户只能去终端跑
// `crush option ...`，而那套 CLI 只覆盖了一部分键，其余要手改 JSON。
//
// 后端走的是上游的 `POST /v1/workspaces/{id}/config/set`（JSONPath 单键写入）。
// 单键是一个原则：整体替换语义的接口（/api/settings）加字段极易误清空别人的
// 数据，而这里每次只碰一个键，失败也只影响那一行。
//
// 白名单在后端（runtime.go 的 writableConfigKeys），每一条都是实测「写进去能
// 读回来」的。前端只负责渲染表单、把值原样交上去——类型校验只有一份。

import { useCallback, useEffect, useState } from "react";
import { useT } from "../../../lib/i18n";
import { errText } from "../../../lib/errors";
import {
  clearRuntimeConfig,
  fetchRuntimeConfig,
  saveRuntimeConfig,
} from "../../../transport/runtime";
import type { RuntimeConfigKey } from "../../../transport/types";
import { Button } from "../../common/Button";
import { Select } from "../../common/Select";
import { IconRefresh, IconTrash } from "../../common/Icons";
import { SettingRow, SettingRows } from "./Section";

/** scope 两档：全局配置对所有项目生效，工作区只影响当前目录。 */
type Scope = 0 | 1;

/**
 * 每个键的中文说明。键名本身是给 crush 看的，用户看不懂 `tui.exit_banner`。
 *
 * 说明必须写「改了会怎样」，不是复述键名——这个页面上的每个开关都直接改变
 * 行为，写错说明比不写更糟。
 */
const KEY_LABEL: Record<string, { zh: string; en: string; descZh: string; descEn: string }> = {
  "options.default_mode": {
    zh: "默认启动模式",
    en: "Default mode",
    descZh: "新建工作区时 Crush 的初始模式：normal 每次请求审批；yolo 跳过审批但仍拒绝危险命令；sysadmin 跳过审批且放行危险命令。日常切换权限请用「设置 → CLI → 默认权限」。",
    descEn: "Initial mode for new workspaces: normal asks for approval; yolo skips prompts but still refuses dangerous commands; sysadmin skips prompts and allows them. For day-to-day changes use Default permission above.",
  },
  "options.request_timeout": {
    zh: "请求超时（秒）",
    en: "Request timeout (s)",
    descZh: "每次模型请求的空闲超时；流式响应只在两个 token 之间停顿超过它才中断。0 表示不超时。",
    descEn: "Idle timeout per model request; streaming is aborted only after this much silence between tokens. 0 disables it.",
  },
  "options.max_background_jobs": {
    zh: "后台任务上限",
    en: "Max background jobs",
    descZh: "同时可运行的后台 shell 数。已结束的任务不占名额；0 或负数恢复默认（50）。",
    descEn: "How many background shells may run at once. Finished jobs do not count; 0 or negative restores the default (50).",
  },
  "options.tui.completions.max_depth": {
    zh: "补全深度",
    en: "Completion depth",
    descZh: "路径补全递归的目录层数。",
    descEn: "How many directory levels path completion walks.",
  },
  "options.tui.completions.max_items": {
    zh: "补全条数",
    en: "Completion items",
    descZh: "补全列表最多显示多少条。",
    descEn: "How many entries the completion list shows at most.",
  },
  "options.disable_metrics": {
    zh: "关闭使用统计",
    en: "Disable metrics",
    descZh: "不再上报匿名使用统计。",
    descEn: "Stop sending anonymous usage metrics.",
  },
  "options.disable_default_providers": {
    zh: "忽略内置模型提供商",
    en: "Ignore built-in providers",
    descZh: "只使用这里配置的提供商，不与内置清单合并。改错会让模型全都不可用。",
    descEn: "Use only the providers configured here, without merging built-ins. Getting this wrong makes every model unavailable.",
  },
  "options.tui.compact_mode": {
    zh: "紧凑模式",
    en: "Compact mode",
    descZh: "TUI 里减少行距与留白。",
    descEn: "Reduce spacing in the TUI.",
  },
  "options.tui.transparent": {
    zh: "透明背景",
    en: "Transparent background",
    descZh: "让终端背景色透出来。",
    descEn: "Let the terminal background show through.",
  },
  "options.tui.mouse": {
    zh: "鼠标支持",
    en: "Mouse support",
    descZh: "关掉后由终端自己处理选择与复制粘贴。",
    descEn: "When off, the terminal handles selection and copy/paste itself.",
  },
  "options.tui.nerd_fonts": {
    zh: "Nerd Font 图标",
    en: "Nerd Font glyphs",
    descZh: "强制开启或关闭图标字形；留空表示自动探测。",
    descEn: "Force glyphs on or off; unset means auto-detect.",
  },
  "options.data_directory": {
    zh: "数据目录",
    en: "Data directory",
    descZh: "会话与配置的存放位置。**只对「全局」生效**：写在当前工作区会被 crush 静默忽略；改完还要到「服务」里重载引擎才用得上。相对路径按工作目录解析，改了旧会话就看不到，慎动。",
    descEn: "Where sessions and config live. **Global scope only**: a workspace-level value is silently ignored by crush, and the engine must be reloaded from Services before it takes effect. Relative paths resolve against the working directory; changing it hides old sessions.",
  },
  "options.initialize_as": {
    zh: "初始化文件名",
    en: "Init file name",
    descZh: "新建项目时生成哪个上下文文件（AGENTS.md / CRUSH.md …）。",
    descEn: "Which context file to create when initializing a project.",
  },
  "options.tui.scrollbar": {
    zh: "滚动条",
    en: "Scrollbar",
    descZh: "聊天区滚动条的显示策略。",
    descEn: "Chat scrollbar visibility.",
  },
  "options.tui.exit_banner": {
    zh: "退出横幅",
    en: "Exit banner",
    descZh: "退出 crush 时那张横幅的样式。",
    descEn: "Style of the banner shown after quitting.",
  },
  "options.tui.diff_mode": {
    zh: "Diff 模式",
    en: "Diff mode",
    descZh: "并排还是上下对比。",
    descEn: "Side-by-side or inline diff.",
  },
  "options.attribution.trailer_style": {
    zh: "提交署名风格",
    en: "Commit trailer",
    descZh: "生成提交信息时附加的署名行。assisted-by 是当前默认。",
    descEn: "Attribution trailer added to generated commits.",
  },
  "options.notifications": {
    zh: "通知方式",
    en: "Notifications",
    descZh: "auto 按环境自动挑；SSH 下通常用 osc。",
    descEn: "auto picks by environment; osc is usual over SSH.",
  },
};

/** 枚举键的中文选项名。值本身是给 crush 的，标签给人看。 */
const CHOICE_LABEL: Record<string, { zh: string; en: string }> = {
  normal: { zh: "普通（每次确认）", en: "Normal (ask each time)" },
  yolo: { zh: "Yolo（跳过审批，拒绝危险命令）", en: "Yolo (skip prompts, refuse dangerous)" },
  sysadmin: { zh: "完全权限（跳过审批，放行一切）", en: "Sysadmin (skip prompts, allow all)" },
  default: { zh: "默认", en: "Default" },
  always: { zh: "总是显示", en: "Always" },
  never: { zh: "从不", en: "Never" },
  compact: { zh: "紧凑", en: "Compact" },
  none: { zh: "不显示", en: "None" },
  unified: { zh: "上下对比", en: "Unified" },
  split: { zh: "并排", en: "Split" },
  "co-authored-by": { zh: "Co-authored-by", en: "Co-authored-by" },
  "assisted-by": { zh: "Assisted-by", en: "Assisted-by" },
  auto: { zh: "自动", en: "Auto" },
  native: { zh: "系统原生", en: "Native" },
  osc: { zh: "OSC 转义", en: "OSC" },
  bell: { zh: "终端响铃", en: "Bell" },
  disabled: { zh: "关闭", en: "Disabled" },
};

/** 把后端给的值渲染成输入框里的字符串。null/undefined → 空串（= 未设置）。 */
function valueToText(v: unknown): string {
  if (v === null || v === undefined) return "";
  if (typeof v === "boolean") return v ? "true" : "false";
  return String(v);
}

/** 把输入框文本解析成要提交的值。语法错了就返回错误文案，不提交。 */
function textToValue(kind: RuntimeConfigKey["kind"], text: string): { value?: unknown; error?: string } {
  const raw = text.trim();
  if (raw === "") return { error: "empty" };
  if (kind === "number") {
    const n = Number(raw);
    if (!Number.isFinite(n)) return { error: "not-a-number" };
    return { value: n };
  }
  if (kind === "bool") {
    if (raw !== "true" && raw !== "false") return { error: "not-a-bool" };
    return { value: raw === "true" };
  }
  return { value: raw };
}

export function AdvancedConfig() {
  const t = useT();
  const [scope, setScope] = useState<Scope>(1);
  const [keys, setKeys] = useState<RuntimeConfigKey[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [savedKey, setSavedKey] = useState<string | null>(null);
  const [busyKey, setBusyKey] = useState<string | null>(null);
  // 草稿只存「用户改过的」那一部分：没改过的行直接显示后端值，
  // 重拉之后自动跟上，不用逐行同步。
  const [drafts, setDrafts] = useState<Record<string, string>>({});

  const load = useCallback(async (s: Scope) => {
    setLoading(true);
    setError(null);
    try {
      const payload = await fetchRuntimeConfig(s);
      setKeys(payload.keys ?? []);
      setDrafts({});
      if (payload.error) setError(payload.error);
    } catch (e) {
      setError("读取配置失败：" + errText(e));
      setKeys([]);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load(scope);
  }, [load, scope]);

  // 后端白名单就是唯一的真相：不在 KEY_LABEL 里的键也要显示（用键名当标题），
  // 这样后端加一个键不需要同时改前端。
  const rows = keys;

  const save = async (item: RuntimeConfigKey, text: string) => {
    const parsed = textToValue(item.kind, text);
    if (parsed.error === "empty") {
      setError(t("请先填写内容；要清除这一项请点右侧的清除按钮。", "Enter a value first; use the clear button to remove this key."));
      return;
    }
    if (parsed.error === "not-a-number") {
      setError(t("这一项需要数字。", "This key needs a number."));
      return;
    }
    if (parsed.error === "not-a-bool") {
      setError(t("这一项只能是 true 或 false。", "This key accepts only true or false."));
      return;
    }
    setBusyKey(item.key);
    setError(null);
    try {
      await saveRuntimeConfig(scope, item.key, parsed.value);
      setSavedKey(item.key);
      // 重拉一次拿回真相：上游对非法值静默丢弃，只看我们的 200 会把
      // 「没生效」显示成「已保存」。
      await load(scope);
      window.setTimeout(() => setSavedKey((cur) => (cur === item.key ? null : cur)), 2000);
    } catch (e) {
      setError(`${item.key} 保存失败：${errText(e)}`);
    } finally {
      setBusyKey(null);
    }
  };

  const clear = async (item: RuntimeConfigKey) => {
    setBusyKey(item.key);
    setError(null);
    try {
      await clearRuntimeConfig(scope, item.key);
      await load(scope);
    } catch (e) {
      setError(`${item.key} 清除失败：${errText(e)}`);
    } finally {
      setBusyKey(null);
    }
  };

  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        <h4 className="text-[13px] font-medium text-ink">{t("配置写入", "Config writes")}</h4>
        <span className="text-[10.5px] text-faint">
          {t("逐键写入 crush 配置文件，改完立即生效", "Write single keys into crush's config file, effective immediately")}
        </span>
        <Button
          variant="ghost"
          size="sm"
          className="ml-auto"
          icon={<IconRefresh size={13} />}
          disabled={loading}
          onClick={() => void load(scope)}
        >
          {t("刷新", "Refresh")}
        </Button>
      </div>

      <div className="mt-2 inline-flex rounded-lg border border-line-strong p-0.5">
        {([1, 0] as const).map((s) => (
          <button
            key={s}
            type="button"
            aria-pressed={scope === s}
            onClick={() => setScope(s)}
            className={`whitespace-nowrap rounded-md px-2.5 py-1 text-[12px] ${
              scope === s ? "bg-panel-strong font-medium text-ink" : "text-muted hover:text-ink"
            }`}
          >
            {s === 1 ? t("当前工作区", "This workspace") : t("全局", "Global")}
          </button>
        ))}
      </div>
      <p className="mt-1 text-[10.5px] leading-relaxed text-muted">
        {scope === 1
          ? t(
              "写入项目目录下的 .crush/crush.json，只影响这一个目录。",
              "Writes to .crush/crush.json inside the project; affects this directory only.",
            )
          : t(
              "写入全局配置（~/.local/share/crush/crush.json），对所有项目生效。",
              "Writes the global config (~/.local/share/crush/crush.json); affects every project.",
            )}
      </p>

      {error && <p className="mt-2 break-words text-[10.5px] leading-relaxed text-warn">{error}</p>}

      {rows.length === 0 ? (
        <p className="mt-3 text-[11px] text-faint">
          {loading ? t("读取中…", "Loading…") : t("没有可写的配置项。", "No writable config keys.")}
        </p>
      ) : (
        <SettingRows>
          {rows.map((item) => {
            const label = KEY_LABEL[item.key];
            const text = drafts[item.key] ?? valueToText(item.value);
            const dirty = drafts[item.key] !== undefined && drafts[item.key] !== valueToText(item.value);
            // 有几类键 crush 只认全局层，工作区级写入会被静默忽略（写盘成功、
            // 启动时不采纳）。与其让用户存完发现没变，不如直接把按钮禁掉。
            const globalOnly = item.key === "options.data_directory" && scope === 1;
            return (
              <SettingRow
                key={item.key}
                stacked
                title={label ? t(label.zh, label.en) : item.key}
                desc={
                  <>
                    {label ? t(label.descZh, label.descEn) : ""}
                    {globalOnly && (
                      <span className="mt-1 block text-warn">
                        {t(
                          "这一项只对「全局」生效，请切到上面的「全局」再改。",
                          "This key only takes effect in Global scope — switch to Global above.",
                        )}
                      </span>
                    )}
                    <span className="mt-1 block font-mono text-[10px] text-faint">{item.key}</span>
                  </>
                }
              >
                <div className="flex items-center gap-1.5">
                  {item.kind === "bool" ? (
                    <Select
                      variant="pill"
                      ariaLabel={label ? t(label.zh, label.en) : item.key}
                      value={text || "false"}
                      options={[
                        { value: "true", label: t("开启", "On") },
                        { value: "false", label: t("关闭", "Off") },
                      ]}
                      onChange={(next) => setDrafts((d) => ({ ...d, [item.key]: next }))}
                      menuWidth={120}
                    />
                  ) : item.choices?.length ? (
                    <Select
                      variant="pill"
                      ariaLabel={label ? t(label.zh, label.en) : item.key}
                      value={text}
                      placeholder={t("未设置", "Unset")}
                      options={item.choices.map((c) => ({
                        value: c,
                        label: CHOICE_LABEL[c] ? t(CHOICE_LABEL[c].zh, CHOICE_LABEL[c].en) : c,
                      }))}
                      onChange={(next) => setDrafts((d) => ({ ...d, [item.key]: next }))}
                      menuWidth={180}
                    />
                  ) : (
                    <input
                      type={item.kind === "number" ? "number" : "text"}
                      aria-label={label ? t(label.zh, label.en) : item.key}
                      value={text}
                      placeholder={t("未设置", "Unset")}
                      onChange={(e) => setDrafts((d) => ({ ...d, [item.key]: e.target.value }))}
                      className="w-36 rounded-lg border border-line-strong bg-transparent px-2 py-1 text-[12px] text-ink placeholder:text-faint focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-brand/40"
                    />
                  )}
                  <Button
                    variant={dirty ? "primary" : "secondary"}
                    size="sm"
                    disabled={!dirty || busyKey === item.key || globalOnly}
                    onClick={() => void save(item, text)}
                  >
                    {savedKey === item.key ? t("已保存", "Saved") : t("保存", "Save")}
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    icon={<IconTrash size={13} />}
                    disabled={busyKey === item.key || item.value === null || item.value === undefined || globalOnly}
                    onClick={() => void clear(item)}
                  >
                    {t("清除", "Clear")}
                  </Button>
                </div>
              </SettingRow>
            );
          })}
        </SettingRows>
      )}
    </>
  );
}
