// 「设置 → IM消息」页的渲染与交互。
//
// 只锁三件用户能看见、错了也难发现的事：
//  1. 六个渠道都列出来，展开才显示输入框；
//  2. 已保存的渠道带「已配置」标记，输入框里是掩码而不是真值；
//  3. 改一个字段后「保存」才可点，点下去只提交改动过的字段。
import { beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

const apiFetch = vi.fn();

vi.mock("../../../lib/runtime", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../../lib/runtime")>();
  return { ...actual, apiFetch: (...args: never[]) => apiFetch(...args) };
});

const { ImSettings } = await import("./ImSettings");
const { useImStore } = await import("../../../store/useImStore");

function reset() {
  cleanup();
  apiFetch.mockReset();
  apiFetch.mockResolvedValue({ channels: {}, path: "/data/.security.json" });
  useImStore.setState({
    saved: null,
    path: null,
    drafts: {},
    touched: {},
    loading: false,
    saving: false,
    error: null,
  });
}

describe("IM消息设置页", () => {
  beforeEach(reset);

  it("六个渠道都在，默认收起", async () => {
    render(<ImSettings />);
    for (const name of ["飞书", "钉钉", "企业微信", "QQ 机器人", "微信个人号（ilink）", "通用 Webhook"]) {
      expect(screen.getByText(name)).toBeTruthy();
    }
    // 收起时不该有输入框
    expect(screen.queryByPlaceholderText("未配置")).toBeNull();
  });

  it("展开一个渠道会显示它的输入框", async () => {
    render(<ImSettings />);
    fireEvent.click(screen.getByText("飞书"));

    await waitFor(() => expect(screen.getAllByPlaceholderText("未配置").length).toBeGreaterThan(0));
    expect(screen.getByText("App ID")).toBeTruthy();
  });

  it("已保存的渠道带「已配置」，输入框回填掩码", async () => {
    apiFetch.mockResolvedValue({
      channels: { weixin: { token: "****abcd" } },
      path: "/data/.security.json",
    });
    render(<ImSettings />);

    await waitFor(() => expect(useImStore.getState().saved).toBeTruthy());
    expect(screen.getByText("已配置")).toBeTruthy();

    fireEvent.click(screen.getByText("微信个人号（ilink）"));
    await waitFor(() => {
      const input = screen.getByDisplayValue("****abcd") as HTMLInputElement;
      expect(input.value).toBe("****abcd");
    });
  });

  // 核心约束：保存只带改动过的字段，未改动的掩码不出现在请求里。
  it("改一个字段后才可保存，且只提交该字段", async () => {
    apiFetch.mockResolvedValue({
      channels: { weixin: { token: "****abcd", baseUrl: "https://a" } },
      path: "/data/.security.json",
    });
    render(<ImSettings />);
    await waitFor(() => expect(useImStore.getState().saved).toBeTruthy());

    fireEvent.click(screen.getByText("微信个人号（ilink）"));
    const tokenInput = (await screen.findByDisplayValue("****abcd")) as HTMLInputElement;

    // 还没改：保存键禁用
    const saveBtn = screen.getByRole("button", { name: "保存" }) as HTMLButtonElement;
    expect(saveBtn.disabled).toBe(true);

    fireEvent.change(tokenInput, { target: { value: "brand-new-token" } });
    await waitFor(() => expect(screen.getByText("有未保存的改动")).toBeTruthy());
    expect((screen.getByRole("button", { name: "保存" }) as HTMLButtonElement).disabled).toBe(false);

    apiFetch.mockResolvedValueOnce({ ok: true, channels: { weixin: { token: "****oken" } } });
    fireEvent.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => {
      const put = apiFetch.mock.calls.find(([, init]) => (init as RequestInit | undefined)?.method === "PUT");
      expect(put).toBeTruthy();
      expect(JSON.parse(String((put![1] as RequestInit).body))).toEqual({ weixin: { token: "brand-new-token" } });
    });
  });

  it("读失败时把原因显示出来", async () => {
    apiFetch.mockRejectedValue(new Error("后端连不上"));
    render(<ImSettings />);

    await waitFor(() => expect(screen.getByText(/后端连不上/)).toBeTruthy());
  });

  // 入站链路还没接通这件事必须一直提醒，避免用户以为配好就能收消息。
  // 原先这里断言「入站链路尚未接通」的提示。链路现在已经接通，
  // 那条提示必须**删掉**——留着就是骗用户「配了也收不到」。
  // 换成断言状态卡在，并且默认显示「未运行」。
  it("页首显示消息桥的运行状态，默认未运行", async () => {
    render(<ImSettings />);
    await waitFor(() => expect(screen.getByText("消息桥未运行")).toBeTruthy());
    // 明确断言旧文案不在了：它是反的，比缺失更有害。
    expect(screen.queryByText(/入站链路尚未接通/)).toBeNull();
  });

  it("运行中时显示「运行中」与渠道数", async () => {
    apiFetch.mockImplementation((url: string) => {
      if (url === "/api/im/status") {
        return Promise.resolve({
          running: true,
          channels: [{ channel: "weixin", reply_ready: true, active: true }],
          pending: 1,
          sessions: { weixin: 2 },
          path: "/data/.im-sessions.json",
        });
      }
      return Promise.resolve({ channels: {}, path: "/data/.security.json" });
    });

    render(<ImSettings />);
    await waitFor(() => expect(screen.getByText("消息桥运行中")).toBeTruthy());
    expect(screen.getByText("可收可回")).toBeTruthy();
  });

  it("渠道只能收不能回时如实说明", async () => {
    apiFetch.mockImplementation((url: string) => {
      if (url === "/api/im/status") {
        return Promise.resolve({
          running: true,
          channels: [{ channel: "feishu", reply_ready: false, active: true }],
          pending: 0,
          sessions: {},
        });
      }
      return Promise.resolve({ channels: {}, path: "/data/.security.json" });
    });

    render(<ImSettings />);
    await waitFor(() => expect(screen.getByText(/回复发不出去/)).toBeTruthy());
  });

  it("点「启动」发起启动请求", async () => {
    const calls: string[] = [];
    // 用一个可变状态模拟后端：start 之后 status 必须变成 running=true。
    // 早先这里把 status 写死成 running=false，启动后补读又把界面覆盖回
    // 「未运行」——那是 mock 自相矛盾，不是实现问题。
    let running = false;
    apiFetch.mockImplementation((url: string, init?: { method?: string }) => {
      calls.push(`${init?.method ?? "GET"} ${url}`);
      if (url === "/api/im/start") running = true;
      if (url === "/api/im/stop") running = false;
      if (url === "/api/im/status" || url === "/api/im/start") {
        return Promise.resolve({
          running,
          channels: [{ channel: "weixin", reply_ready: true, active: true }],
          pending: 0,
          sessions: {},
        });
      }
      return Promise.resolve({ channels: {}, path: "/data/.security.json" });
    });

    render(<ImSettings />);
    const btn = await screen.findByText("启动");
    fireEvent.click(btn);

    await waitFor(() => expect(calls).toContain("POST /api/im/start"));
    // 启停必须用 POST：GET 会被链接预取误触发。
    await waitFor(() => expect(screen.getByText("消息桥运行中")).toBeTruthy());
  });
});
