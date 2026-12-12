// 「设置 → 服务」：ccrush 自身 + crush 编码代理的运行状态与开关。
//
// 这一块原来挂在「设置 → CLI」页尾，而 CLI 页在普通 PC 上一点开就报错：那些
// 按钮背后是包的 `cmd/main` 生命周期脚本，PC 上根本没有这个脚本。进程状态本身
// 是有用的诊断信息（能看出 crush 在不在跑），所以不删——挪到独立页签，并在
// 后端说明「这台机器上不归我管」时把按钮禁用、把原因写在最上面。
//
// 职责边界：页面只转发动作、显示状态——不自己认 pid 文件，也不拼命令行。
// 引擎（crush）由 ccrush 后端托管，所以三个按钮打的全是引擎：启动 / 停止 /
// 重载。**面板不提供重启 ccrush 自己**——那会让发起请求的连接先断，随后的
// 启动步骤永远跑不到。重启走应用中心或 systemctl。

import { useEffect } from "react";
import { useT } from "../../../lib/i18n";
import { useServiceStore } from "../../../store/useServiceStore";
import { Button } from "../../common/Button";
import { IconAlert, IconCheck, IconRefresh, IconSpark, IconStop } from "../../common/Icons";
import { Section, SettingRow, SettingRows } from "./Section";
import { StatusPill } from "./StatusPill";

export function ServiceSettingsPage() {
  const t = useT();
  const svc = useServiceStore((s) => s.status);
  const svcError = useServiceStore((s) => s.error);
  const svcBusy = useServiceStore((s) => s.busy);
  const svcOutput = useServiceStore((s) => s.lastOutput);
  const loadService = useServiceStore((s) => s.load);
  const runService = useServiceStore((s) => s.run);

  useEffect(() => {
    void loadService();
  }, [loadService]);

  // 按钮可用性分两个判据，**不要再合并成一个 disabled**：
  //   - engine_managed：后端能不能托管引擎（二进制找得到、且引擎在本机），
  //     决定启动 / 停止 / 重载能不能点。
  //   - engine_owned：引擎此刻确实是本服务拉起来的，决定「停止」能不能点；
  //     否则那只是别人的进程，不该被杀。
  // 两个字段都按「undefined 视为可用」处理：老后端不返回它们，那种情况下
  // 按钮原本就是能用的，误禁用比误放开更伤——用户会以为功能坏了。
  const notManaged = svc?.managed === false;
  const engineCapable = svc?.engine_managed !== false;
  const engineOwned = svc?.engine_owned !== false;
  const busy = !!svcBusy;

  return (
    <div className="mx-auto max-w-2xl">
      <div className="flex items-center gap-2">
        <h3 className="text-[15px] font-semibold text-ink">{t("服务管理", "Services")}</h3>
        <Button
          variant="ghost"
          size="sm"
          className="ml-auto"
          icon={<IconRefresh size={13} />}
          disabled={!!svcBusy}
          onClick={() => void loadService()}
        >
          {t("刷新", "Refresh")}
        </Button>
      </div>
      <p className="mt-1 text-[11px] leading-relaxed text-muted">
        {t(
          "Web 控制台与编码代理两个进程。编码代理崩溃或改完配置后可以在这里直接重载，当前页面不会断。",
          "The web console and the coding agent. If the agent crashes or after a config change you can reload it here; this page stays connected.",
        )}
      </p>

      {notManaged && (
        <div className="mt-3 flex items-start gap-2 rounded-lg border border-line bg-panel p-2.5">
          <span className="mt-0.5 shrink-0 text-warn">
            <IconAlert size={13} />
          </span>
          <p className="text-[11px] leading-relaxed text-muted">
            {t(
              "当前不是 fnOS 应用包部署：面板管不了这两个进程，下面只显示状态。需要重启请在终端执行 ",
              "This is not a fnOS package install: the panel cannot manage these processes, so status below is read-only. Restart from a terminal with ",
            )}
            <code className="rounded bg-panel-strong px-1 py-0.5 font-mono text-[10.5px] text-ink-2">
              systemctl --user restart ccrush.service
            </code>
          </p>
        </div>
      )}

      <Section
        title={t("运行状态", "Status")}
        desc={t(
          "两个端口都回健康才算「运行中」：进程活着但没监听，用不了。",
          "Running means both ports answer their health check — a live process that listens on nothing is still unusable.",
        )}
      >
        <SettingRows>
          <SettingRow
            title={t("当前状态", "Current state")}
            desc={
              <>
                {t("进程标识来自 pid 文件；健康以端口探测为准。", "Process ids come from pid files; health is decided by port probes.")}
                {svc && (
                  <span className="mt-1 block font-mono text-[10px] text-faint">
                    {svc.procs.map((p) => `${p.name} ${p.running ? `pid ${p.pid}` : "—"}`).join(" · ")}
                  </span>
                )}
                {svc && (
                  <span className="mt-0.5 block font-mono text-[10px] text-faint">
                    crush {svc.crush_ok ? "ok" : "down"} :{svc.crush_port} · web {svc.web_ok ? "ok" : "down"} :{svc.web_port}
                  </span>
                )}
              </>
            }
          >
            <div className="flex items-center gap-2">
              <StatusPill
                tone={svc?.running ? "ok" : "warn"}
                icon={svc?.running ? <IconCheck size={10} /> : <IconAlert size={10} />}
              >
                {svc?.running ? t("运行中", "Running") : t("未运行", "Stopped")}
              </StatusPill>
            </div>
          </SettingRow>

          <SettingRow
            stacked
            title={t("控制", "Controls")}
            desc={
              !engineCapable
                ? t(
                    "这台机器上的进程不归本应用管理：找不到引擎二进制。下面只显示状态。",
                    "These processes are not managed by this app here: no engine binary was found. Status below is read-only.",
                  )
                : svc?.running
                  ? t(
                      "重载只重启编码代理并重新认领工作区，当前页面不会断。重启 ccrush 本身请走应用中心或终端。",
                      "Reload restarts the agent and re-claims workspaces without dropping this page. To restart the console itself, use the app center or a terminal.",
                    )
                  : t(
                      "启动会先拉起编码代理，等它健康后再起 Web 控制台。",
                      "Start brings the agent up first, then the console once the agent is healthy.",
                    )
            }
          >
            <div className="flex flex-wrap items-center gap-2">
              {svc?.running ? (
                <>
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<IconRefresh size={13} />}
                    disabled={busy || !engineCapable}
                    onClick={() => void runService("reload")}
                  >
                    {t("重载", "Reload")}
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<IconStop size={13} />}
                    disabled={busy || !engineCapable || !engineOwned}
                    onClick={() => void runService("stop")}
                  >
                    {t("停止", "Stop")}
                  </Button>
                </>
              ) : (
                <Button
                  variant="primary"
                  size="sm"
                  icon={<IconSpark size={13} />}
                  disabled={busy || !engineCapable}
                  onClick={() => void runService("start")}
                >
                  {t("启动", "Start")}
                </Button>
              )}
            </div>
            {/* 引擎不是本服务拉起来的：能看能重载，但不能停——那是别人的进程。 */}
            {svc?.running && engineCapable && !engineOwned && (
              <p className="mt-2 text-[10.5px] leading-relaxed text-muted">
                {t(
                  "编码代理不是由本服务启动的（可能来自系统服务或终端），因此不提供「停止」：杀掉别人的进程不属于本应用的职责。",
                  "The agent was not started by this service (systemd or a terminal, most likely), so Stop is hidden: killing someone else's process is not this app's job.",
                )}
              </p>
            )}
          </SettingRow>
        </SettingRows>
      </Section>

      {/* 失败原因与原始输出都显示出来：只说「失败了」等于没说。
          引擎动作的 -crush-bin / -crush-data-dir 是什么、端口被谁占着，
          这些细节只在这段输出里。 */}
      {svcError && <p className="mt-2 break-words text-[10.5px] leading-relaxed text-warn">{svcError}</p>}
      {svcOutput && (
        <pre className="mt-2 max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md border border-line bg-panel p-2 font-mono text-[10px] leading-relaxed text-muted">
          {svcOutput}
        </pre>
      )}
    </div>
  );
}
