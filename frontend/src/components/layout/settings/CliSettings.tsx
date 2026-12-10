import { useState } from "react";
import { useAppStore } from "../../../store/useAppStore";
import { useLocale, useT } from "../../../lib/i18n";
import { permissionLabel } from "../../../lib/labels";
import {
  isDangerousPermissionMode,
  permissionModeHint,
  permissionModeWarning,
  permissionModeOptionsFor,
  resolvePermissionMode,
  sandboxModesUsable,
} from "../../../lib/permissionModes";
import { Select } from "../../common/Select";
import { permissionModeIcon } from "../../common/PermissionModeIcon";
import { askConfirm } from "../../common/SystemDialogs";
import { SettingRow, SettingRows } from "./Section";
import { AdvancedConfig } from "./AdvancedConfig";

/**
 * 「设置 → CLI」：只放真正接了后端的能力。
 *
 * 原先这页还列着「默认会话模式 / 命令沙箱 / 常驻会话数 / 空闲回收 /
 * 并发子代理数 / 子代理递归深度 / 免审批命令前缀」——它们都是上游 claude CLI
 * 的进程启动参数，ccrush 用的是 crush，后端 /api/settings 只处理
 * providers / selected / permission_mode，其余字段全部忽略（GET 返回硬编码默认值）。
 * 保存后会弹回原值，是坏功能，已按用户要求删除。
 *
 * 唯一保留的开关是「默认权限」：它走 PUT /api/settings → setPermissionMode
 * → crush 的 `POST /permissions/mode`，真实生效。
 * 子代理嵌套默认禁止（不再提供递归深度开关）；免批命令由工作区
 * .crushrc 的 `permissions allow ...` 配置，界面不再重复暴露。
 *
 * 页尾的「配置写入」是另一类东西：它不经过 /api/settings 的表单提交，而是把
 * 单个键直接写进 crush 配置文件（见 AdvancedConfig.tsx）。服务管理那一块已搬去
 * 独立的「服务」页签——它管的是进程，与这一页的参数不是同一回事，而它原先挂在
 * 这里正是普通 PC 上点开 CLI 页就报错的原因。
 */
export function CliSettings() {
  const t = useT();
  const locale = useLocale();
  const sandbox = useAppStore((s) => s.sandbox);
  const settings = useAppStore((s) => s.settings);
  const saveSettings = useAppStore((s) => s.saveSettings);
  const [savedAt, setSavedAt] = useState<number | null>(null);

  const sandboxUsable = sandboxModesUsable(true, sandbox?.available);

  const changeDefaultMode = (next: string) => {
    const current = settings?.permission_mode ?? "";
    if (next === current) return;
    const apply = () => {
      void saveSettings({ permission_mode: next }).then((ok) => {
        if (ok) setSavedAt(Date.now());
      });
    };
    // permissionModeWarning 对普通档位也返回一个空标题/空说明的对象，
    // 所以必须先按危险档位筛一遍：否则选「仅查看」也会弹确认框，而没挂
    // SystemDialogs 时 askConfirm 直接回 false，补丁永远发不出去。
    if (isDangerousPermissionMode(next)) {
      const warn = permissionModeWarning(next, locale);
      void askConfirm({
        title: warn.title || t("切换权限模式", "Switch permission mode"),
        message: warn.message,
        danger: true,
        confirmText: t("确认", "Confirm"),
      }).then((yes) => {
        if (yes) apply();
      });
      return;
    }
    apply();
  };

  return (
    <div className="mx-auto max-w-2xl">
      <div className="flex items-center gap-2">
        <h3 className="text-[15px] font-semibold text-ink">{t("CLI 设置", "CLI")}</h3>
        {savedAt && <span className="ml-auto text-[10.5px] text-faint">{t("已保存", "Saved")}</span>}
      </div>
      <p className="mt-1 text-[11px] leading-relaxed text-muted">
        {t(
          "默认权限对新会话生效；下面的配置写入直接改 crush 的配置文件。",
          "Default permission applies to new sessions; the config writes below change crush's config file directly.",
        )}
      </p>

      <SettingRows>
        <SettingRow
          title={t("默认权限", "Default permission")}
          desc={t("新建会话时使用的权限模式。", "Permission mode for new sessions.")}
        >
          <Select
            variant="pill"
            ariaLabel={t("默认权限", "Default permission")}
            value={resolvePermissionMode(settings?.permission_mode, sandboxUsable)}
            onChange={(next) => void changeDefaultMode(next)}
            leading={permissionModeIcon(resolvePermissionMode(settings?.permission_mode, sandboxUsable), 13)}
            options={permissionModeOptionsFor(
              resolvePermissionMode(settings?.permission_mode, sandboxUsable),
              sandboxUsable,
            ).map((m) => ({
              value: m,
              label: permissionLabel(m, locale),
              hint: permissionModeHint(m, locale),
              icon: permissionModeIcon(m),
              danger: isDangerousPermissionMode(m),
            }))}
            menuWidth={240}
          />
        </SettingRow>
      </SettingRows>

      <div className="mt-7">
        <AdvancedConfig />
      </div>
    </div>
  );
}
