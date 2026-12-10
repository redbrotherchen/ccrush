// 状态胶囊：只走主题令牌，别在这里写死 emerald/amber 色值。

import type { ReactNode } from "react";

export function StatusPill({
  tone,
  icon,
  children,
}: {
  tone: "ok" | "warn";
  icon?: ReactNode;
  children: ReactNode;
}) {
  const cls = tone === "ok" ? "bg-ok/10 text-ok" : "bg-warn/10 text-warn";
  return (
    <span className={`inline-flex shrink-0 items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] ${cls}`}>
      {icon}
      {children}
    </span>
  );
}
