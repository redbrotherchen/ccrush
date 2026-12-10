import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ServiceSettingsPage } from "./ServiceSettingsPage";
import { useServiceStore } from "../../../store/useServiceStore";
import type { ServiceStatus } from "../../../transport/types";

const baseStatus: ServiceStatus = {
  running: true,
  procs: [
    { name: "crush", pid: 111, running: true },
    { name: "ccrush", pid: 222, running: true },
  ],
  crush_url: "http://127.0.0.1:18089",
  web_port: 18090,
  crush_port: 18089,
  crush_ok: true,
  web_ok: true,
  log_dir: "/vol3/@appdata/ccrush/logs",
};

function seed(status: ServiceStatus | null) {
  useServiceStore.setState({
    status,
    error: null,
    loading: false,
    busy: null,
    lastOutput: null,
    load: vi.fn(async () => {}),
    run: vi.fn(async () => true),
  });
}

describe("设置 → 服务", () => {
  beforeEach(() => {
    localStorage.clear();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // 真机（fpk 安装）上 managed=true：按钮可用。
  it("托管环境里显示运行中，三个控制按钮可点", () => {
    seed({ ...baseStatus, managed: true });
    render(<ServiceSettingsPage />);
    expect(screen.getByText("运行中")).toBeInTheDocument();
    for (const name of ["重载", "重启", "停止"]) {
      expect(screen.getByRole("button", { name })).toBeEnabled();
    }
    expect(screen.queryByText(/不是 fnOS 应用包部署/)).toBeNull();
  });

  // 普通 PC 上 managed=false：状态照常显示，但按钮必须禁用，并把原因和
  // 真正能用的命令写在最上面。这是「点开 CLI 页就报错」那个问题的修法。
  it("非托管环境里禁用全部按钮并说明原因", () => {
    seed({ ...baseStatus, managed: false });
    render(<ServiceSettingsPage />);
    expect(screen.getByText(/不是 fnOS 应用包部署/)).toBeInTheDocument();
    expect(screen.getByText("systemctl --user restart crush-server.service")).toBeInTheDocument();
    for (const name of ["重载", "重启", "停止"]) {
      expect(screen.getByRole("button", { name })).toBeDisabled();
    }
    // 状态依然如实显示：进程到底在不在跑，是这一页最有用的一条信息。
    expect(screen.getByText("运行中")).toBeInTheDocument();
  });

  it("未运行时只给启动按钮，非托管环境下同样禁用", () => {
    seed({ ...baseStatus, managed: false, running: false, crush_ok: false, web_ok: false });
    render(<ServiceSettingsPage />);
    expect(screen.getByText("未运行")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "启动" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "重载" })).toBeNull();
  });

  it("老后端不返回 managed 时按可用处理（不误禁用）", () => {
    seed({ ...baseStatus });
    render(<ServiceSettingsPage />);
    expect(screen.getByRole("button", { name: "重载" })).toBeEnabled();
    expect(screen.queryByText(/不是 fnOS 应用包部署/)).toBeNull();
  });

  it("点重载转发对应动作", async () => {
    const run = vi.fn(async () => true);
    useServiceStore.setState({ status: { ...baseStatus, managed: true }, run, load: vi.fn(async () => {}) });
    render(<ServiceSettingsPage />);
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "重载" }));
    });
    await waitFor(() => expect(run).toHaveBeenCalledWith("reload"));
  });
});
