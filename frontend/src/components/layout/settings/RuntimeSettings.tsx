// 「设置 → 运行时」：工作区里那些「开关」类状态。
//
// 这一页存在的理由：MCP 服务器连没连上、技能有没有被关掉、LSP 启没启动，都是
// 用户排查「模型怎么不好好干活」时要看的第一批信息，而它们原先在界面上完全
// 不可见——只能去 crush 的 TUI 里翻。
//
// 三张表的数据都来自 crush server 的进程内状态（/api/runtime），不是本地文件：
// 关掉的 MCP 会在上游重启后重新推导，界面显示的就是此刻真实生效的那份。

import { useEffect } from "react";
import { useT } from "../../../lib/i18n";
import { useRuntimeStore } from "../../../store/useRuntimeStore";
import { Button } from "../../common/Button";
import { IconAlert, IconCheck, IconRefresh, IconSpark, IconStop } from "../../common/Icons";
import { Section, SettingRow, SettingRows } from "./Section";
import { StatusPill } from "./StatusPill";

/** 一行开关。用原生 checkbox：这一页是密集表格，胶囊开关在窄屏会挤断行。 */
function Toggle({
  checked,
  disabled,
  label,
  onChange,
}: {
  checked: boolean;
  disabled?: boolean;
  label: string;
  onChange: (next: boolean) => void;
}) {
  return (
    <label className="inline-flex cursor-pointer items-center">
      <input
        type="checkbox"
        role="switch"
        aria-label={label}
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
        className="h-4 w-4 accent-[var(--brand)] disabled:cursor-not-allowed disabled:opacity-40"
      />
    </label>
  );
}

export function RuntimeSettings() {
  const t = useT();
  const data = useRuntimeStore((s) => s.data);
  const error = useRuntimeStore((s) => s.error);
  const loading = useRuntimeStore((s) => s.loading);
  const busy = useRuntimeStore((s) => s.busy);
  const load = useRuntimeStore((s) => s.load);
  const toggleMcp = useRuntimeStore((s) => s.toggleMcp);
  const toggleSkill = useRuntimeStore((s) => s.toggleSkill);
  const startLsp = useRuntimeStore((s) => s.startLsp);
  const stopLsp = useRuntimeStore((s) => s.stopLsp);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <div className="mx-auto max-w-2xl">
      <div className="flex items-center gap-2">
        <h3 className="text-[15px] font-semibold text-ink">{t("工作区运行时", "Workspace runtime")}</h3>
        <Button
          variant="ghost"
          size="sm"
          className="ml-auto"
          icon={<IconRefresh size={13} />}
          disabled={loading}
          onClick={() => void load()}
        >
          {t("刷新", "Refresh")}
        </Button>
      </div>
      <p className="mt-1 text-[11px] leading-relaxed text-muted">
        {t(
          "这些开关直接作用在正在运行的工作区上，改完立刻生效。",
          "These switches act on the running workspace and take effect immediately.",
        )}
        {data?.workspace && (
          <span className="ml-1 break-all font-mono text-[10px] text-faint">{data.workspace}</span>
        )}
      </p>

      {error && <p className="mt-2 break-words text-[10.5px] leading-relaxed text-warn">{error}</p>}

      <div className="mt-6 space-y-7">
        <Section
          title={t("MCP 服务器", "MCP servers")}
          desc={t(
            "状态来自 crush 的连接结果；关掉之后工具会从模型的可用列表里消失。",
            "State comes from crush's connection result; disabling removes the server's tools from the model.",
          )}
        >
          {!data ? (
            <p className="text-[11px] text-faint">{loading ? t("读取中…", "Loading…") : t("暂无数据", "No data")}</p>
          ) : data.mcp.length === 0 ? (
            <p className="text-[11px] text-faint">{t("这个工作区没有配置 MCP 服务器。", "This workspace has no MCP servers configured.")}</p>
          ) : (
            <SettingRows>
              {data.mcp.map((m) => (
                <SettingRow
                  key={m.name}
                  title={m.name}
                  desc={
                    <>
                      <span className="inline-flex flex-wrap items-center gap-1.5">
                        <StatusPill
                          tone={m.state === "connected" ? "ok" : "warn"}
                          icon={m.state === "connected" ? <IconCheck size={10} /> : <IconAlert size={10} />}
                        >
                          {m.disabled ? t("已关闭", "Disabled") : m.state || t("未启动", "Not started")}
                        </StatusPill>
                        {m.state === "connected" && (
                          <span className="text-[10px] text-faint">
                            {t(`${m.tool_count} 个工具`, `${m.tool_count} tools`)}
                          </span>
                        )}
                        {m.channel && <span className="text-[10px] text-faint">{t("通道", "channel")}</span>}
                      </span>
                      {m.error && <span className="mt-1 block break-words text-[10px] text-warn">{m.error}</span>}
                    </>
                  }
                >
                  <Toggle
                    checked={!m.disabled}
                    disabled={busy === `mcp:${m.name}`}
                    label={t(`启用 ${m.name}`, `Enable ${m.name}`)}
                    onChange={(next) => void toggleMcp(m.name, next)}
                  />
                </SettingRow>
              ))}
            </SettingRows>
          )}
        </Section>

        <Section
          title={t("LSP", "LSP")}
          desc={t(
            "crush 会按目录里的标记文件（go.mod、package.json 等）自动挑 LSP。上游只能「全停」，没有按名字停单个的接口。",
            "crush picks LSPs from marker files (go.mod, package.json, …). Upstream can only stop all of them, there is no per-name stop.",
          )}
          actions={
            <div className="flex items-center gap-1.5">
              <Button
                variant="secondary"
                size="sm"
                icon={<IconSpark size={13} />}
                disabled={!!busy}
                onClick={() => void startLsp(data?.workspace)}
              >
                {t("探测并启动", "Detect & start")}
              </Button>
              <Button
                variant="ghost"
                size="sm"
                icon={<IconStop size={13} />}
                disabled={!!busy || !data?.lsps.length}
                onClick={() => void stopLsp()}
              >
                {t("全部停止", "Stop all")}
              </Button>
            </div>
          }
        >
          {data && data.lsps.length > 0 ? (
            <div className="flex flex-wrap gap-1.5">
              {data.lsps.map((name) => (
                <span
                  key={name}
                  className="inline-flex items-center gap-1 rounded-full bg-ok/10 px-1.5 py-0.5 font-mono text-[10px] text-ok"
                >
                  <IconCheck size={10} />
                  {name}
                </span>
              ))}
            </div>
          ) : (
            <p className="text-[11px] text-faint">
              {t("当前没有已启动的 LSP（没有匹配的语言标记文件时不启动）。", "No LSP is running (none starts without a matching marker file).")}
            </p>
          )}
        </Section>

        <Section
          title={t("技能", "Skills")}
          desc={t(
            "只列 crush 已加载的技能，也就是模型此刻真能看到的那批。关掉不会删文件。",
            "Only skills crush has loaded — the ones the model can see right now. Disabling does not delete files.",
          )}
        >
          {data && data.skills.length > 0 ? (
            <SettingRows>
              {data.skills.map((s) => (
                <SettingRow
                  key={s.name}
                  title={s.name}
                  desc={
                    <>
                      {s.description || "—"}
                      {s.source && <span className="mt-1 block font-mono text-[10px] text-faint">{s.source}</span>}
                    </>
                  }
                >
                  <Toggle
                    checked={!s.disabled}
                    disabled={busy === `skill:${s.name}`}
                    label={t(`启用 ${s.name}`, `Enable ${s.name}`)}
                    onChange={(next) => void toggleSkill(s.name, next)}
                  />
                </SettingRow>
              ))}
            </SettingRows>
          ) : (
            <p className="text-[11px] text-faint">{t("这个工作区没有已加载的技能。", "No skills loaded for this workspace.")}</p>
          )}
        </Section>
      </div>
    </div>
  );
}
