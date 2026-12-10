import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { RuntimeSettings } from "./RuntimeSettings";
import { useRuntimeStore } from "../../../store/useRuntimeStore";
import type { RuntimePayload } from "../../../transport/types";

const PAYLOAD: RuntimePayload = {
  workspace: "/work/proj",
  workspace_id: "ws-1",
  permission_mode: "default",
  lsps: ["gopls"],
  theme: null,
  mcp: [
    { name: "qqgw", state: "connected", tool_count: 2, channel: true, disabled: false },
    { name: "broken", state: "error", tool_count: 0, channel: false, disabled: false, error: "spawn ENOENT" },
    { name: "off", state: "", tool_count: 0, channel: false, disabled: true },
  ],
  skills: [
    { name: "github", description: "GitHub CLI 助手", source: "system", disabled: false },
    { name: "pt", description: "抓种", source: "personal", disabled: true },
  ],
};

function seed(payload: RuntimePayload | null, extra: Partial<ReturnType<typeof useRuntimeStore.getState>> = {}) {
  useRuntimeStore.setState({
    data: payload,
    error: null,
    loading: false,
    busy: null,
    load: vi.fn(async () => {}),
    toggleMcp: vi.fn(async () => true),
    toggleSkill: vi.fn(async () => true),
    startLsp: vi.fn(async () => true),
    stopLsp: vi.fn(async () => true),
    setPermission: vi.fn(async () => true),
    ...extra,
  });
}

describe("设置 → 运行时", () => {
  beforeEach(() => {
    localStorage.clear();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("MCP 三种状态都如实显示：连上 / 出错 / 被关掉", () => {
    seed(PAYLOAD);
    render(<RuntimeSettings />);
    expect(screen.getByText("connected")).toBeInTheDocument();
    expect(screen.getByText("2 个工具")).toBeInTheDocument();
    // 出错的把原因原样带出来——那是唯一能定位问题的线索。
    expect(screen.getByText("spawn ENOENT")).toBeInTheDocument();
    // 被用户关掉的不能显示成「未连接」。
    expect(screen.getByText("已关闭")).toBeInTheDocument();
  });

  it("关掉一个 MCP 时按钮回调带 (name, enabled)", async () => {
    const toggleMcp = vi.fn(async () => true);
    seed(PAYLOAD, { toggleMcp });
    render(<RuntimeSettings />);
    await act(async () => {
      fireEvent.click(screen.getByRole("switch", { name: "启用 qqgw" }));
    });
    await waitFor(() => expect(toggleMcp).toHaveBeenCalledWith("qqgw", false));
  });

  it("技能开关按名字转发，且已关闭的技能开关是关着的", () => {
    seed(PAYLOAD);
    render(<RuntimeSettings />);
    expect(screen.getByText("GitHub CLI 助手")).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "启用 github" })).toBeChecked();
    expect(screen.getByRole("switch", { name: "启用 pt" })).not.toBeChecked();
  });

  it("LSP 列出已启动的名字；没启动时给出解释而不是空白", () => {
    seed(PAYLOAD);
    const { unmount } = render(<RuntimeSettings />);
    expect(screen.getByText("gopls")).toBeInTheDocument();
    unmount();

    seed({ ...PAYLOAD, lsps: [] });
    render(<RuntimeSettings />);
    expect(screen.getByText(/当前没有已启动的 LSP/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "全部停止" })).toBeDisabled();
  });

  it("「探测并启动」把当前工作区路径传下去", async () => {
    const startLsp = vi.fn(async () => true);
    seed(PAYLOAD, { startLsp });
    render(<RuntimeSettings />);
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "探测并启动" }));
    });
    await waitFor(() => expect(startLsp).toHaveBeenCalledWith("/work/proj"));
  });

  it("后端报的部分失败要显示，不能当成全空", () => {
    seed({ ...PAYLOAD, error: "部分数据读取失败：boom" }, { error: "部分数据读取失败：boom" });
    render(<RuntimeSettings />);
    expect(screen.getByText("部分数据读取失败：boom")).toBeInTheDocument();
  });

  it("还没有数据时显示占位，不崩", () => {
    seed(null);
    render(<RuntimeSettings />);
    expect(screen.getByText("暂无数据")).toBeInTheDocument();
  });
});
