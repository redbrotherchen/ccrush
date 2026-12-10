import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { CliSettings } from "./CliSettings";
import { SystemDialogs } from "../../common/SystemDialogs";
import { useAppStore } from "../../../store/useAppStore";

// 「设置 → CLI」只保留真正接了后端的能力：默认权限 + 配置写入。
//
// 原先页尾那块「服务管理」已经搬到独立的「服务」页签：它管的是进程启停，
// 而后端在普通 PC 上没有生命周期脚本，点开 CLI 页就会撞上一个「找不到
// cmd/main」的报错——那正是这次要修的问题。
describe("设置 → CLI", () => {
  const saveSettings = vi.fn(async () => true);

  beforeEach(() => {
    localStorage.clear();
    saveSettings.mockClear();
    // 配置写入区一挂载就拉一次白名单，这里给个空表让断言只看结构。
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ scope: 1, keys: [] }), { status: 200 })),
    );
    useAppStore.setState({
      settings: { permission_mode: "workspaceEdit" } as never,
      info: null,
      sessions: [],
      sandbox: null,
      settingsSaving: false,
      saveSettings: saveSettings as never,
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("只显示默认权限这一项设置，页尾换成配置写入", () => {
    const { container } = render(<CliSettings />);
    expect(screen.getByText("默认权限")).toBeInTheDocument();
    for (const title of ["并发子代理", "子代理递归深度", "常驻会话数", "空闲回收", "免审批命令前缀"]) {
      expect(screen.queryByText(title)).toBeNull();
    }
    const ownRows = container.querySelector(".mt-1.border-t");
    const rows = [...(ownRows?.children ?? [])].filter((el) => (el as HTMLElement).className.includes("border-b"));
    expect(rows.map((row) => row.firstElementChild?.textContent)).toHaveLength(1);
    // 服务管理**不在**这一页了。
    expect(screen.queryByText("服务管理")).toBeNull();
    expect(screen.getByText("配置写入")).toBeInTheDocument();
  });

  it("默认权限走下拉，选中后落 permission_mode 补丁", async () => {
    useAppStore.setState((s) => ({ settings: { ...s.settings, permission_mode: "default" } as never }));
    render(<CliSettings />);
    expect(screen.getByRole("button", { name: "默认权限" })).toHaveTextContent("工作区内修改");
    await act(async () => {
      screen.getByRole("button", { name: "默认权限" }).click();
    });
    await act(async () => {
      screen.getByRole("option", { name: /^仅查看/ }).click();
    });
    expect(saveSettings).toHaveBeenCalledWith({ permission_mode: "readOnly" });
  });

  it("默认权限的菜单项与触发器都带档位图标", () => {
    render(<CliSettings />);
    const trigger = screen.getByRole("button", { name: "默认权限" });
    expect(trigger.querySelector("svg")).not.toBeNull();

    fireEvent.click(trigger);
    for (const name of [/^仅查看/, /^工作区内修改/, /^完全权限/]) {
      expect(screen.getByRole("option", { name }).querySelector("svg")).not.toBeNull();
    }
    expect(screen.queryByRole("option", { name: /^计划模式/ })).toBeNull();
    expect(screen.getByText("能看能跑只读命令，写文件会被拒绝")).toBeInTheDocument();
  });

  it("配置里仍停在 plan 时下拉如实显示它，而不是折成别的档", () => {
    useAppStore.setState((s) => ({ settings: { ...s.settings, permission_mode: "plan" } as never }));
    render(<CliSettings />);
    const trigger = screen.getByRole("button", { name: "默认权限" });
    expect(trigger).toHaveTextContent("计划模式");
    fireEvent.click(trigger);
    expect(screen.getByRole("option", { name: /^计划模式/ })).toBeInTheDocument();
  });

  it("默认权限选「完全权限」先确认，取消则不落补丁", async () => {
    render(
      <>
        <SystemDialogs />
        <CliSettings />
      </>,
    );
    await act(async () => {
      screen.getByRole("button", { name: "默认权限" }).click();
    });
    await act(async () => {
      screen.getByRole("option", { name: /^完全权限/ }).click();
    });
    expect(await screen.findByText("切换到「跳过权限」？")).toBeInTheDocument();
    await act(async () => {
      screen.getByRole("button", { name: "取消" }).click();
    });
    expect(saveSettings).not.toHaveBeenCalledWith({ permission_mode: "bypassPermissions" });
  });
});
