// 「设置 → 服务」：ccrush 自身 + crush 编码代理的运行状态与开关。
//
// 这一块原来挂在「设置 → CLI」页尾，而 CLI 页在普通 PC 上一点开就报错：那些
// 按钮背后是包的 `cmd/main` 生命周期脚本，PC 上根本没有这个脚本。进程状态本身
// 是有用的诊断信息（能看出 crush 在不在跑），所以不删——挪到独立页签，并在
// 后端说明「这台机器上不归我管」时把按钮禁用、把原因写在最上面。
//
// 职责边界：两个进程在真机上由包的 `cmd/main` 托管，页面这边只转发动作、显示
// 状态——不自己认 pid 文件，也不拼命令行。那是唯一实现那一侧的职责。

import { useEffect } from "react";
import { useT } from "../../../lib/i18n";
import { useServiceStore } from "../../../store/useServiceStore";
import { Button } from "../../common/Button";
import { IconAlert, IconCheck, IconRefresh, IconRetry, IconSpark, IconStop } from "../../common/Icons";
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

  // managed === false 是「跑起来了但进程不归本应用管」。undefined 时按可用处理：
  // 老后端不返回这个字段，那种情况下按钮原本就是能用的。
  const notManaged = svc?.managed === false;
  const disabled = !!svcBusy || notManaged;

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
          "Web 控制台与编码代理两个进程。真机上崩溃或改完配置后可以在这里直接拉起，不需要重启整个应用。",
          "The web console and the coding agent. On an installed package you can restart them here after a crash or a config change, without restarting the whole app.",
        )}
      </p>

      {notManaged && (
        <div className="mt-3 flex items-start gap-2 rounded-lg border border-line bg-panel p-2.5">
          <span className="mt-0.5 shrink-0 text-warn">
            <IconAlert size={13} />
          </span>
          <p className="text-[11px] leading-relaxed text-muted">
            {t(
              "当前不是 fnOS 应用包部署：这两个进程由系统服务托管，面板无法启停。下面只显示状态；需要重启请在终端执行 ",
              "This is not a fnOS package install: the processes are managed by the system service, so the panel cannot start or stop them. Status below is read-only; restart from a terminal with ",
            )}
            <code className="rounded bg-panel-strong px-1 py-0.5 font-mono text-[10.5px] text-ink-2">
              systemctl --user restart crush-server.service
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
            title={t("控制", "Controls")}
            desc={
              notManaged
                ? t("这些进程不归本应用管理，按钮已禁用。", "These processes are not managed by this app, so the buttons are disabled.")
                : svc?.running
                  ? t(
                      "重载只重启编码代理并重新认领工作区，当前页面不会断；重启会连本页面一起换掉。",
                      "Reload restarts the agent and re-claims workspaces without dropping this page; restart replaces this page too.",
                    )
                  : t(
                      "启动会按顺序拉起两个进程，编码代理健康后才起 Web 控制台。",
                      "Start brings both up in order, waiting for the agent to be healthy before the console.",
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
                    disabled={disabled}
                    onClick={() => void runService("reload")}
                  >
                    {t("重载", "Reload")}
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<IconRetry size={13} />}
                    disabled={disabled}
                    onClick={() => void runService("restart")}
                  >
                    {t("重启", "Restart")}
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<IconStop size={13} />}
                    disabled={disabled}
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
                  disabled={disabled}
                  onClick={() => void runService("start")}
                >
                  {t("启动", "Start")}
                </Button>
              )}
            </div>
          </SettingRow>
        </SettingRows>
      </Section>

      {/* 失败原因与脚本原话都显示出来：只说「失败了」等于没说，
          cmd/main 的输出才是唯一能定位问题的那一行。 */}
      {svcError && <p className="mt-2 break-words text-[10.5px] leading-relaxed text-warn">{svcError}</p>}
      {svcOutput && (
        <pre className="mt-2 max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md border border-line bg-panel p-2 font-mono text-[10px] leading-relaxed text-muted">
          {svcOutput}
        </pre>
      )}
    </div>
  );
}
