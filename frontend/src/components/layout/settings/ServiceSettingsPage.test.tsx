import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ServiceSettingsPage } from "./ServiceSettingsPage";
import { useServiceStore } from "../../../store/useServiceStore";
import type { ServiceStatus } from "../../../transport/types";

const baseStatus: ServiceStatus = {
  managed: true,
  engine_managed: true,
  engine_owned: true,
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

  // 真机（fpk 安装）上引擎由本服务托管：按钮全可用。面板不提供「重启」。
  it("托管环境里显示运行中，三个控制按钮可点", () => {
    seed({ ...baseStatus });
    render(<ServiceSettingsPage />);
    expect(screen.getByText("运行中")).toBeInTheDocument();
    for (const name of ["重载", "停止"]) {
      expect(screen.getByRole("button", { name })).toBeEnabled();
    }
    expect(screen.queryByRole("button", { name: "重启" })).toBeNull();
    expect(screen.queryByText(/不是 fnOS 应用包部署/)).toBeNull();
  });

  // 普通 PC：后端管不了引擎（没有同目录二进制）。状态照常显示，按钮必须禁用，
  // 并把原因和真正能用的命令写在最上面。
  it("引擎不可托管时禁用全部按钮并说明原因", () => {
    seed({ ...baseStatus, managed: false, engine_managed: false });
    render(<ServiceSettingsPage />);
    expect(screen.getByText(/不是 fnOS 应用包部署/)).toBeInTheDocument();
    expect(screen.getByText("systemctl --user restart ccrush.service")).toBeInTheDocument();
    for (const name of ["重载", "停止"]) {
      expect(screen.getByRole("button", { name })).toBeDisabled();
    }
    expect(screen.getByText("运行中")).toBeInTheDocument();
  });

  // 最常见的 PC 形态：引擎是 systemd 起的。能看、能重载（重载会拉起自己的），
  // 但**不能停**——那不是我们的进程。
  it("引擎由外部托管时保留重载、禁用停止并解释原因", () => {
    seed({ ...baseStatus, engine_owned: false });
    render(<ServiceSettingsPage />);
    expect(screen.getByRole("button", { name: "重载" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "停止" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "重启" })).toBeNull();
    expect(screen.getByText(/不是由本服务启动的/)).toBeInTheDocument();
  });

  it("未运行时只给启动按钮，引擎不可托管时禁用", () => {
    seed({
      ...baseStatus,
      managed: false,
      engine_managed: false,
      running: false,
      crush_ok: false,
      web_ok: false,
    });
    render(<ServiceSettingsPage />);
    expect(screen.getByText("未运行")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "启动" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "重载" })).toBeNull();
  });

  it("未运行但引擎可托管时给启动按钮", () => {
    seed({
      ...baseStatus,
      managed: false,
      engine_owned: false,
      running: false,
      crush_ok: false,
      web_ok: false,
    });
    render(<ServiceSettingsPage />);
    expect(screen.getByRole("button", { name: "启动" })).toBeEnabled();
  });

  it("老后端不返回能力位时按可用处理（不误禁用）", () => {
    const legacy: ServiceStatus = {
      running: true,
      procs: baseStatus.procs,
      crush_url: baseStatus.crush_url,
      web_port: baseStatus.web_port,
      crush_port: baseStatus.crush_port,
      crush_ok: true,
      web_ok: true,
      log_dir: baseStatus.log_dir,
    };
    seed(legacy);
    render(<ServiceSettingsPage />);
    expect(screen.getByRole("button", { name: "重载" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "停止" })).toBeEnabled();
    expect(screen.queryByText(/不是 fnOS 应用包部署/)).toBeNull();
  });

  it("点重载转发对应动作", async () => {
    const run = vi.fn(async () => true);
    useServiceStore.setState({ status: { ...baseStatus }, run, load: vi.fn(async () => {}) });
    render(<ServiceSettingsPage />);
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "重载" }));
    });
    await waitFor(() => expect(run).toHaveBeenCalledWith("reload"));
  });
});
