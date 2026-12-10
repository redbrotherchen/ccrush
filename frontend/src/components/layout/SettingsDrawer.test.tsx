import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { SettingsDrawer } from "./SettingsDrawer";

// 模型页（含凭证明文处理）已从设置页签挪到左侧栏功能区（整页视图，见 FeaturePage）：
// 它的用例在 settings/ModelsSettings.test.tsx，这里只钉住抽屉自己的那几页。
describe("设置页签", () => {
  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: 200 })));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // 模型 / 技能 / 插件 / MCP 的入口都已挪到左侧栏功能区，设置抽屉里不再有这四页。
  // 注意「大模型」是另一页：它是配好之后还要反复回来改的东西，第四位专门给它。
  it("不再包含模型 / 技能 / 插件 / MCP 页签", async () => {
    await act(async () => {
      render(<SettingsDrawer open onClose={() => {}} />);
    });
    const nav = screen.getByRole("navigation");
    for (const name of ["模型", "技能", "插件", "MCP"]) {
      expect(within(nav).queryByRole("button", { name })).toBeNull();
    }
    expect(within(nav).getByRole("button", { name: "通用" })).toBeInTheDocument();
    expect(within(nav).getByRole("button", { name: "关于" })).toBeInTheDocument();
  });

  // CLI 页紧排在「通用」后面：它放的是最常调的两项子代理限制与空闲回收。
  it("CLI 页排在第二个", async () => {
    await act(async () => {
      render(<SettingsDrawer open onClose={() => {}} />);
    });
    const nav = screen.getByRole("navigation");
    const names = within(nav)
      .getAllByRole("button")
      .map((b) => b.textContent);
    expect(names[0]).toBe("通用");
    expect(names[1]).toBe("CLI");
  });

  // 页签顺序：通用 / CLI / 服务 / 运行时 / 目录 / 大模型 / IM消息 / 关于。
  //
  // 「服务」与「运行时」紧跟在 CLI 后面：它们原本一个挂在 CLI 页尾（服务管理，
  // 在普通 PC 上一点就报错）、一个完全没有入口。两者都是「排查为什么不好用」
  // 时要看的东西，摆在参数页旁边比塞在末尾顺手。
  it("服务与运行时紧跟 CLI，大模型仍在目录之后", async () => {
    await act(async () => {
      render(<SettingsDrawer open onClose={() => {}} />);
    });
    const nav = screen.getByRole("navigation");
    const names = within(nav)
      .getAllByRole("button")
      .map((b) => b.textContent);
    expect(names).toEqual(["通用", "CLI", "服务", "运行时", "目录", "大模型", "IM消息", "关于"]);
  });

  // 后端没有 /api/settings/proxy 与 TCP 访问配置接口，这两页已从抽屉移除。
  it("不再包含坏掉的「加速 / 访问」页签", async () => {
    await act(async () => {
      render(<SettingsDrawer open onClose={() => {}} />);
    });
    const nav = screen.getByRole("navigation");
    for (const name of ["加速", "代理", "访问"]) {
      expect(within(nav).queryByRole("button", { name })).toBeNull();
    }
  });
});

// 移动端导航是一条横向滚动条：七项在 360px 宽里放不下，从侧栏「有更新」直接落到
// 靠后的页（IM消息 / 关于）时，选中项可能整颗在屏幕外——用户看不到「现在在哪一页」。
describe("设置导航的可见性", () => {
  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: 200 })));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // 动机就是「从侧栏『有更新』直接落到靠后的页」：打开那一刻选中的页签
  // 可能在屏幕外，必须先把它滚进来，而不是等用户自己点一下。
  it("带着初始页签打开时就把该页签滚进视野", async () => {
    const spy = vi.fn();
    const proto = Element.prototype as unknown as { scrollIntoView?: unknown };
    const original = proto.scrollIntoView;
    proto.scrollIntoView = spy;
    try {
      await act(async () => {
        render(<SettingsDrawer open onClose={() => {}} initialTab="im" />);
      });
      const nav = screen.getByRole("navigation");
      const im = within(nav).getByRole("button", { name: "IM消息" });
      expect(spy).toHaveBeenCalled();
      expect(spy.mock.instances[0]).toBe(im);
      expect(spy).toHaveBeenCalledWith({ block: "nearest", inline: "nearest" });
    } finally {
      proto.scrollIntoView = original;
    }
  });

  it("切页签后把当前项滚进视野", async () => {
    const spy = vi.fn();
    // jsdom 没有 scrollIntoView：装上桩再卸掉。
    const proto = Element.prototype as unknown as { scrollIntoView?: unknown };
    const original = proto.scrollIntoView;
    proto.scrollIntoView = spy;
    try {
      await act(async () => {
        render(<SettingsDrawer open onClose={() => {}} />);
      });
      spy.mockClear();
      const nav = screen.getByRole("navigation");
      const about = within(nav).getByRole("button", { name: "关于" });

      fireEvent.click(about);
      await act(async () => {});

      expect(spy).toHaveBeenCalled();
      expect(spy.mock.instances[0]).toBe(about);
    } finally {
      proto.scrollIntoView = original;
    }
  });
});
