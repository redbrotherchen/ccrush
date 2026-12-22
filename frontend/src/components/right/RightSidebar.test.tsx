import { beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { RightSidebar, RightSidebarDock, clampWidth, revealTabInStrip } from "./RightSidebar";
import { useSidebarStore } from "../../store/useSidebarStore";
import { useAppStore } from "../../store/useAppStore";

// 面板本身另有实现细节（文件树 / 文件预览），这里只验证标签页自己的开合逻辑。
vi.mock("./FilesPanel", () => ({ FilesPanel: () => <div>FILES</div> }));
vi.mock("./SubagentPanel", () => ({ SubagentPanel: () => <div>SUB</div> }));
vi.mock("./FileTabPanel", () => ({ FileTabPanel: ({ path }: { path: string }) => <div>FILE-TAB {path}</div> }));

beforeEach(() => {
  localStorage.clear();
});

function setup() {
  const onClose = vi.fn();
  render(<RightSidebar cwd="/w" onClose={onClose} />);
  return { onClose };
}

const openStart = () => fireEvent.click(screen.getByRole("button", { name: "回到开始页" }));
const openFiles = () => fireEvent.click(screen.getByRole("button", { name: /工作区文件/ }));
const split = () => fireEvent.click(screen.getByLabelText("分栏"));
const fold = () => fireEvent.click(screen.getByLabelText("关闭这一栏"));

/**
 * 开一个文件标签：走 store 上那条一次性请求，与对话里点「在右侧栏打开」同一条路。
 *
 * 这一组用例原先拿 Git / 终端 / 轨迹标签当「凑出第二颗标签」的道具，那三种标签
 * 已经下线（开始页只剩「工作区文件」一张卡）。但拖拽重排、关闭回落、刷新恢复、
 * 分栏归属这些行为与标签是什么种类无关，仍然要测——文件标签就是现在能开出
 * 多颗的那个入口。
 */
const openFile = (path: string) =>
  act(() => {
    useSidebarStore.getState().requestOpenFile(path);
  });

/** 标签条里的标签顺序（拖动中的提示线也带 data-tab-*，按 data-tab-id 取才是标签）。 */
const tabOrder = () => [...document.querySelectorAll("[data-tab-id]")].map((el) => el.getAttribute("data-tab-id") ?? "");

describe("RightSidebar 开始页栅格", () => {
  // 列数按容器宽度切，不看视口：右侧栏是拖出来的，宽度和 viewport 没关系。
  // jsdom 不算容器查询，只能钉住这组类名，防止被人改回写死的两列。
  it("窄了排一列、宽了才两列（容器查询）", () => {
    setup();
    const grid = screen.getByRole("button", { name: /工作区文件/ }).parentElement!;
    expect(grid.parentElement!.className).toContain("@container");
    expect(grid.className).toContain("grid-cols-1");
    expect(grid.className).toContain("@min-[21rem]:grid-cols-2");
  });
});

describe("RightSidebar 收起侧栏", () => {
  // 移动端关抽屉是高频动作：卸载会把标签、当前选中项、终端 PTY 一起丢掉。
  // 判定看**外层壳的 class**：jsdom 不加载 Tailwind，`hidden` 不是 computed style，
  // `toBeVisible()` 在这里永远是 true。
  function dock(open: boolean, covered = false) {
    const onClose = vi.fn();
    const r = render(<RightSidebarDock open={open} covered={covered} cwd="/w" onClose={onClose} />);
    const shell = () => screen.getByLabelText("工作区侧栏").parentElement!;
    return {
      onClose,
      shell,
      set: (next: boolean, nextCovered = covered) =>
        r.rerender(<RightSidebarDock open={next} covered={nextCovered} cwd="/w" onClose={onClose} />),
    };
  }

  it("关掉再打开时已打开的标签还在，当前选中的也没变", () => {
    const { onClose, shell, set } = dock(true);
    expect(shell().className).toBe("contents");
    openFiles();
    openStart();
    openFile("a.ts");
    expect(screen.getByText("FILE-TAB a.ts")).toBeInTheDocument();

    set(false);
    // 收起：只是隐藏，标签与面板都还在 DOM 里（重新打开不必从头开标签）。
    expect(shell().className).toBe("hidden");
    expect(screen.getByText("FILE-TAB a.ts")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "a.ts" })).toBeInTheDocument();

    set(true);
    expect(shell().className).toBe("contents");
    // 文件标签仍是选中的那个，没有被重置回「文件」或开始页。
    expect(screen.getByText("FILE-TAB a.ts").closest("div.hidden")).toBeNull();
    expect(screen.getByText("FILES").closest("div.hidden")).not.toBeNull();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("功能区整页视图盖住时同样只隐藏", () => {
    const { shell, set } = dock(true);
    fireEvent.click(screen.getByRole("button", { name: /工作区文件/ }));
    set(true, true);
    expect(shell().className).toBe("hidden");
    set(true, false);
    expect(shell().className).toBe("contents");
    expect(screen.getByText("FILES")).toBeInTheDocument();
  });

  it("重新可见时补一次数据刷新（收起不再靠重新挂载重拉）", () => {
    const setCwd = vi.fn(async () => {});
    useSidebarStore.setState({ setCwd } as never);
    const { set } = dock(true);
    expect(setCwd).toHaveBeenCalledTimes(1); // 首次挂载
    set(false);
    expect(setCwd).toHaveBeenCalledTimes(1); // 收起不该发请求
    set(true);
    expect(setCwd).toHaveBeenCalledTimes(2);
    expect(setCwd).toHaveBeenLastCalledWith("/w");
  });

  it("从没打开过就不挂载（懒加载 chunk 不该为没开过的侧栏下载）", () => {
    dock(false);
    expect(screen.queryByLabelText("工作区侧栏")).toBeNull();
  });
});

describe("RightSidebar 标签页", () => {
  beforeEach(() => {
    localStorage.clear();
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("默认停在开始页：只一张卡片，不自动打开「文件」，也不显示 +", () => {
    setup();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
    // Git / 终端 / 轨迹三张卡已下线：开始页不该再出现它们的入口。
    expect(screen.queryByRole("button", { name: /^Git/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /新建终端/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /执行轨迹/ })).toBeNull();
    expect(screen.queryByText("FILES")).toBeNull();
    // 已经在开始页了，+ 点了不会有任何变化，不摆。
    expect(screen.queryByRole("button", { name: "回到开始页" })).toBeNull();
  });

  it("点开始页的卡片才打开对应标签", () => {
    setup();
    openFiles();
    expect(screen.getByText("FILES")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^文件$/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "回到开始页" })).toBeInTheDocument();
  });

  // 终端一多，标签条会横向滚出去：`+` 跟着滚走就再也回不到开始页了，
  // 所以它必须在滚动容器**外面**（对齐 DSH 的 panel chrome）。
  it("+ 固定在标签滚动区之外", () => {
    setup();
    openFiles();
    const plus = screen.getByRole("button", { name: "回到开始页" });
    expect(plus.closest(".overflow-x-auto")).toBeNull();
  });

  it("+ 直接回到开始页，不弹下拉菜单；标签只隐藏不卸载", () => {
    setup();
    openFiles();
    openStart();

    expect(screen.queryByRole("menu")).toBeNull();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
    // 文件面板仍在 DOM 里（开始页只是盖在上面），标签按钮也还在。
    expect(screen.getByText("FILES").closest("div.hidden")).not.toBeNull();
    expect(screen.getByRole("button", { name: /^文件$/ })).toBeInTheDocument();
  });

  it("文件面板标签是单例：再点一次卡片只切回去，不会开第二份", () => {
    setup();
    openFiles();
    expect(screen.getByText("FILES")).toBeInTheDocument();
    openStart();
    openFiles();
    expect(screen.getAllByRole("button", { name: /^文件$/ })).toHaveLength(1);
  });

  it("关掉当前标签后切到相邻标签", () => {
    setup();
    openFile("a.ts");
    openFile("b.ts"); // 当前是 b.ts

    fireEvent.click(screen.getByRole("button", { name: "关闭 b.ts" }));

    expect(screen.queryByText("FILE-TAB b.ts")).toBeNull();
    // 只剩 a.ts 那颗，且它是可见的那个
    expect(screen.getByText("FILE-TAB a.ts").closest("div.hidden")).toBeNull();
  });

  it("关掉所有标签后回到开始页", () => {
    setup();
    openFiles();
    fireEvent.click(screen.getByRole("button", { name: "关闭 文件" }));

    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
    expect(screen.queryByText("FILES")).toBeNull();
  });

  // 标签一多就横向溢出。滚动条不画（8px 细条压在 56px 高的标题行下沿）。
  // 标签条横向溢出时**不劫持纵向滚轮**：那一排是侧栏里的窄条，读者真正要滚的是下面
  // 的面板内容。曾经把纵向滚轮换算成横向（换算必须 preventDefault），鼠标停在标签上
  // 就再也滚不动文件树。横向留给浏览器原生的触控板横滑与 Shift+滚轮。
  it("标签行不显示滚动条，且纵向滚轮不被劫持（交给下面的面板）", () => {
    setup();
    openFile("a.ts");
    openFile("b.ts");
    const strip = screen.getByRole("button", { name: "a.ts" }).closest(".dsh-scroll-none") as HTMLElement;
    expect(strip).not.toBeNull();
    // 不显示滚动条靠的是 dsh-scroll-none（不用 dsh-scroll 那份 8px 细条）。
    expect(strip.className).not.toContain("dsh-scroll ");
    // 横向溢出仍然要能滚（这里只钉住容器本身可滚，不是靠 JS 吃掉滚轮）。
    expect(strip.className).toContain("overflow-x-auto");
    Object.defineProperty(strip, "scrollWidth", { value: 600, configurable: true });
    Object.defineProperty(strip, "clientWidth", { value: 200, configurable: true });

    const event = new WheelEvent("wheel", { deltaY: 40, bubbles: true, cancelable: true });
    strip.dispatchEvent(event);

    expect(strip.scrollLeft).toBe(0); // 不再被换算成横向
    expect(event.defaultPrevented).toBe(false); // 放行，滚轮去滚下面的面板
  });
});

// 标签条藏了滚动条，新开的标签又接在最右：窄栏里一开出来就是半截，看起来像
// 「点了没反应」。所以选中的标签要自己滚进视野——只走最小距离，且只在这一刻滚，
// 不跟着宽度拖动 / 重渲染一直拽。
describe("revealTabInStrip", () => {
  type Rect = { left: number; right: number; width: number };
  const box = (left: number, width: number): Rect => ({ left, right: left + width, width });

  /** 造一个可写 `scrollLeft` 的容器（jsdom 没有布局，`scrollLeft` 是只读的 0）。 */
  function makeStrip(width: number, scrollLeft = 0) {
    const el = document.createElement("div");
    let left = scrollLeft;
    const calls: { left: number; behavior?: string }[] = [];
    Object.defineProperty(el, "clientWidth", { value: width, configurable: true });
    Object.defineProperty(el, "getBoundingClientRect", { value: () => box(0, width), configurable: true });
    Object.defineProperty(el, "scrollLeft", {
      get: () => left,
      set: (v: number) => {
        left = v;
      },
      configurable: true,
    });
    el.scrollTo = ((options: ScrollToOptions) => {
      calls.push({ left: options.left ?? 0, behavior: options.behavior });
      left = options.left ?? 0;
    }) as typeof el.scrollTo;
    return { el, calls, at: () => left };
  }

  function makeTab(left: number, width: number) {
    const el = document.createElement("span");
    Object.defineProperty(el, "getBoundingClientRect", { value: () => box(left, width), configurable: true });
    return el;
  }

  it("已经在视野里就一动不动", () => {
    const { el, calls } = makeStrip(200);
    expect(revealTabInStrip(el, makeTab(30, 90))).toBe(false);
    expect(calls).toHaveLength(0);
  });

  it("右边露不全时最小距离滚过去，动画是平滑的", () => {
    const { el, calls, at } = makeStrip(200);
    expect(revealTabInStrip(el, makeTab(150, 110))).toBe(true);
    // 200(容器右沿) - 260(标签右沿) + 6(停靠边距)
    expect(calls).toEqual([{ left: 66, behavior: "smooth" }]);
    expect(at()).toBe(66);
  });

  it("左边被切掉时往回滚", () => {
    const { el, calls } = makeStrip(200, 100);
    // 标签左沿 -20（已被容器的左沿切掉）：-20 - 0 - 6
    revealTabInStrip(el, makeTab(-20, 80));
    expect(calls).toEqual([{ left: 74, behavior: "smooth" }]);
  });

  it("标签比容器还宽时不留边距（否则左右互相顶，永远差几像素）", () => {
    const { el, calls } = makeStrip(200);
    revealTabInStrip(el, makeTab(0, 240));
    expect(calls).toEqual([{ left: 40, behavior: "smooth" }]);
  });

  it("收起侧栏（量到 0 宽）时不动，也不报错", () => {
    const { el, calls } = makeStrip(0);
    expect(revealTabInStrip(el, makeTab(10, 90))).toBe(false);
    expect(revealTabInStrip(null, makeTab(10, 90))).toBe(false);
    expect(calls).toHaveLength(0);
  });

  it("prefers-reduced-motion 下直接跳过去，不做动画", () => {
    const original = window.matchMedia;
    window.matchMedia = ((query: string) => ({
      matches: query.includes("prefers-reduced-motion"),
      media: query,
      onchange: null,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => false,
    })) as unknown as typeof window.matchMedia;
    try {
      const { el, calls, at } = makeStrip(200);
      revealTabInStrip(el, makeTab(150, 110));
      expect(calls).toHaveLength(0);
      expect(at()).toBe(66);
    } finally {
      window.matchMedia = original;
    }
  });

  it("打开标签后（选中的那个在视野外）自动滚过去", async () => {
    setup();
    openFile("a.ts");
    const strip = screen.getByRole("button", { name: "a.ts" }).closest(".dsh-scroll-none") as HTMLElement;
    expect(strip).not.toBeNull();

    // jsdom 没有布局：容器钉成 0..120，每个标签 80 宽、按 DOM 顺序排在 idx*80 处。
    const rect = (left: number, width: number) => ({ left, right: left + width, width, top: 0, bottom: 0, height: 0, x: left, y: 0, toJSON: () => ({}) }) as DOMRect;
    const original = Element.prototype.getBoundingClientRect;
    Object.defineProperty(strip, "clientWidth", { value: 120, configurable: true });
    const scrollTo = vi.fn();
    Object.defineProperty(strip, "scrollTo", { value: scrollTo, configurable: true });
    Element.prototype.getBoundingClientRect = function (this: Element) {
      if (this === strip) return rect(0, 120);
      const tabs = [...document.querySelectorAll("[data-tab-id]")];
      const at = tabs.indexOf(this);
      return at < 0 ? rect(0, 0) : rect(at * 80, 80);
    };
    try {
      // 再开一个文件标签：它接在第一颗后面、落在容器外。
      openFile("b.ts");
      // 第二个标签 80..160，容器右沿 120：160 - 120 + 6
      await waitFor(() => expect(scrollTo).toHaveBeenCalledWith({ left: 46, behavior: "smooth" }));
    } finally {
      Element.prototype.getBoundingClientRect = original;
    }
  });
});

describe("RightSidebar 停靠与宽度", () => {
  function setViewport(width: number) {
    Object.defineProperty(window, "innerWidth", { value: width, configurable: true, writable: true });
  }

  it("宽度不能把对话区挤到 420px 以下", () => {
    // 1108 - 280(左栏) - 420(对话) = 408
    expect(clampWidth(680, 1108)).toBe(408);
    // 宽屏下用户值说了算
    expect(clampWidth(680, 1600)).toBe(680);
    // 视口再小也不低于最小宽度（此时会切浮层，不参与挤压）
    expect(clampWidth(680, 800)).toBe(300);
  });

  it("窗口缩小时宽度自动收敛，不用等用户拖动", () => {
    localStorage.setItem("ccweb-right-width", "680");
    setViewport(1600);
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    const aside = screen.getByLabelText("工作区侧栏");
    expect(aside.style.getPropertyValue("--right-w")).toBe("680px");

    // 1600 → 1100：右栏最多 1100 - 280(左栏) - 420(对话) = 400
    setViewport(1100);
    fireEvent(window, new Event("resize"));
    expect(aside.style.getPropertyValue("--right-w")).toBe("400px");
  });

  it("视口够宽才停靠，窄屏改成浮层", () => {
    setViewport(1400);
    const wide = render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByLabelText("调整侧栏宽度")).not.toHaveClass("hidden");
    wide.unmount();

    setViewport(900);
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByLabelText("调整侧栏宽度")).toHaveClass("hidden");
    setViewport(1024);
  });

  // 拖动条跨在侧栏左边界上（外 4px 落在对话区，内 4px 落在侧栏里）。
  // 不给它层级的话，侧栏内部的面板（Git 的提交框/文件列表、终端的 xterm）会先于它
  // 命中指针：拖到内侧那半截时既没有 col-resize，hover 高亮也被面板背景盖掉一半，
  // 肉眼看到的就是「拖动条在面板边缘断开」。jsdom 不算层叠，只能钉住类名。
  it("拖动条要压在面板内容之上，否则内侧半截收不到指针", () => {
    setViewport(1400);
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    const handle = screen.getByLabelText("调整侧栏宽度");
    expect(handle.className).toContain("z-20");
    // 仍然是贴在左缘、且跨出侧栏 4px（对话区那一侧也要能拖到）
    expect(handle.className).toContain("-left-1");
  });
});

describe("RightSidebar 换工作区", () => {
  // 换工作区时只留「文件面板」标签（它跟着工作区走，换目录只是重拉一棵树），
  // 其余标签都结束：子代理只在那条对话里成立，文件标签的 `path` 又是相对旧目录写的。
  it("换工作区只留文件面板标签，其余结束", () => {
    const { rerender } = (() => {
      const onClose = vi.fn();
      const r = render(<RightSidebar cwd="/w" onClose={onClose} />);
      return { rerender: (cwd: string) => r.rerender(<RightSidebar cwd={cwd} onClose={onClose} />) };
    })();

    openFiles();
    openFile("a.ts");
    expect(screen.getByText("FILE-TAB a.ts")).toBeInTheDocument();

    rerender("/w2");

    // 文件面板留着，文件标签结束。
    expect(screen.getByText("FILES")).toBeInTheDocument();
    expect(screen.queryByText(/FILE-TAB/)).toBeNull();
  });

  // 文件标签的 `path` 是**相对旧工作区**的写法。留着它，`FileTabPanel` 会拿新 cwd +
  // 旧相对路径去读另一个目录里的同名文件：标题还是那个名字，内容却换了一棵树；
  // 而且在新工作区点开同一个相对路径时会被按「已经开着」切过去，永远看不到真文件。
  it("换工作区同样结束文件标签（相对路径对不上新目录）", () => {
    const onClose = vi.fn();
    const r = render(<RightSidebar cwd="/w" onClose={onClose} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/a.ts", seq: 1 } });
    });
    expect(screen.getByText(/FILE-TAB src\/a\.ts/)).toBeInTheDocument();

    r.rerender(<RightSidebar cwd="/w2" onClose={onClose} />);
    expect(screen.queryByText(/FILE-TAB/)).toBeNull();
    expect(screen.queryByRole("button", { name: "a.ts" })).toBeNull();
  });
});

describe("RightSidebar 刷新后恢复标签", () => {
  // 移动端切回前台被回收 WebView、从飞牛 App 重进、直接刷新，都是整棵子树重新挂载
  // ——「关掉只隐藏不卸载」管不到那一次。标签状态因此落盘（`lib/rightTabs`）。
  function remount(cwd = "/w") {
    const onClose = vi.fn();
    const r = render(<RightSidebar cwd={cwd} onClose={onClose} />);
    return { onClose, unmount: r.unmount, rerender: (next: string) => r.rerender(<RightSidebar cwd={next} onClose={onClose} />) };
  }

  beforeEach(() => {
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("文件面板与文件标签、当前选中项都回来", () => {
    const first = remount();
    openFiles();
    openStart();
    openFile("a.ts");
    first.unmount();

    remount();
    expect(screen.getByRole("button", { name: /^文件$/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "a.ts" })).toBeInTheDocument();
    // 文件标签是刷新前选中的那个，不是回到开始页
    expect(screen.getByText("FILE-TAB a.ts").closest("div.hidden")).toBeNull();
    expect(screen.getByText("FILES").closest("div.hidden")).not.toBeNull();
  });

  // 序号必须接着存档里的最大值往下编：从 1 重起会撞上刚恢复出来的那颗，
  // React 的 key 与「已经开着就切过去」的判据都会错。
  it("新文件标签接着恢复出来的序号编号，不撞 id", () => {
    const first = remount();
    openFile("a.ts");
    openFile("b.ts");
    expect(tabOrder()).toEqual(["file-1", "file-2"]);
    first.unmount();

    remount();
    openFile("c.ts");
    expect(tabOrder()).toEqual(["file-1", "file-2", "file-3"]);
    expect(screen.getAllByText("FILE-TAB c.ts")).toHaveLength(1);
  });

  it("换了工作区再打开：不把上一目录的标签搬过去", () => {
    const first = remount("/w");
    openFiles();
    first.unmount();

    // 存档是按 cwd 记的：/w2 上没有这一份，照旧开始页。
    remount("/w2");
    expect(screen.queryByText("FILES")).toBeNull();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
  });

  it("子代理标签只在同一条对话里恢复", () => {
    const first = remount();
    act(() => useAppStore.setState({ subagentView: { agentId: "agent-1", label: "researcher", nonce: 1 } }));
    expect(screen.getByText("SUB")).toBeInTheDocument();
    first.unmount();

    // 换了一条对话再重进：那条子代理不属于它，不恢复。
    act(() => useAppStore.setState({ activeId: "sess-2" }));
    remount();
    expect(screen.queryByText("SUB")).toBeNull();
  });

  it("返回开始页的那一栏不会被存档拽回标签页", () => {
    const first = remount();
    openFiles();
    openStart();
    first.unmount();

    remount();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
    expect(screen.getByText("FILES").closest("div.hidden")).not.toBeNull();
  });
});

describe("RightSidebar 首次挂载就消费请求", () => {
  // 侧栏首次打开是「先登记请求、再挂载」：ChatPane 先把请求写进 store，再把 rightOpen
  // 置真。挂载时 `setCwd` 会跑——它**不能顺手清掉 openRequest**，否则刚点的那一次
  // 被扔掉，用户看到的是「点『在右侧栏打开』只开了侧栏，没进预览」，再点一次才有效。
  it("冷启动（store 里 cwd 还是空）也能一次进到文件标签", () => {
    useSidebarStore.setState({ openRequest: { path: "probe/quad.png", seq: 1 }, cwd: "" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    // 文件是**独立标签**（一个文件一个），不是「文件」标签里的预览态。
    expect(screen.getByRole("button", { name: "quad.png" })).toBeInTheDocument();
    expect(screen.getByText(/FILE-TAB/)).toBeInTheDocument();
    // 请求已经被消费掉（不会留着被下一次挂载重放）。
    expect(useSidebarStore.getState().openRequest).toBeNull();
  });
});

describe("RightSidebar 的一次性请求", () => {
  // 两条请求都在 store 里：只靠组件内的 ref 记「已处理」会在重新挂载时归零，
  // 把上一次的请求重放一遍。
  //
  // 注意「重新挂载」现在的含义变了：侧栏收起只隐藏不卸载，真正重新挂载是**刷新
  // 页面**，而标签状态本身是落盘的（见 `lib/rightTabs`）。所以「请求没被重放」要看
  // 的是**用户已经关掉的那个标签没有自己长回来**，而不是「什么标签都没有」。
  beforeEach(() => {
    // 侧栏本来就在 /w 上（生产中关掉再打开时 store 里的 cwd 没变）：这样首次挂载
    // 的 setCwd 不会走到「换 cwd 顺手清请求」的分支，重放问题才暴露得出来。
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("「在右侧栏打开」消费后关掉侧栏再打开，不会又开文件标签", () => {
    useSidebarStore.setState({ openRequest: { path: "probe/quad.png", seq: 1 } });
    const first = render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByText(/FILE-TAB/)).toBeInTheDocument();
    // 请求已经出队：store 里不再挂着它
    expect(useSidebarStore.getState().openRequest).toBeNull();
    // 用户把那个文件标签关掉
    fireEvent.click(screen.getByRole("button", { name: "关闭 quad.png" }));
    first.unmount();

    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    // 关掉的标签不会因为重挂载把旧请求重放一遍而长回来。
    expect(screen.queryByText(/FILE-TAB/)).toBeNull();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
  });

  it("「查看子代理对话」同样只消费一次", () => {
    useAppStore.setState({ subagentView: { agentId: "agent-1", label: "researcher", nonce: 1 } });
    const first = render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByText("SUB")).toBeInTheDocument();
    expect(useAppStore.getState().subagentView).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "关闭 researcher" }));
    first.unmount();

    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.queryByText("SUB")).toBeNull();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();
  });
});

describe("RightSidebar 切对话时关掉别的对话的子代理", () => {
  // 子代理标签带着打开时的 sessionId：切到另一条对话之后它读的还是上一段对话的子代理
  // 转录，右边挂着一份与眼前这一轮毫无关系的内容（用户报过）。
  beforeEach(() => {
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("切走之后那个标签没了，同一条对话里再切回来也不会自己回来", () => {
    const r = render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => useAppStore.setState({ subagentView: { agentId: "agent-1", label: "researcher", nonce: 1 } }));
    expect(screen.getByText("SUB")).toBeInTheDocument();

    // 切到另一条对话：标签被关掉，这一栏回到开始页（它是唯一那个标签）。
    act(() => useAppStore.setState({ activeId: "sess-2" }));
    expect(screen.queryByText("SUB")).toBeNull();
    expect(screen.getByRole("button", { name: /工作区文件/ })).toBeInTheDocument();

    // 切回原对话：子代理标签不会自己长回来（重新打开仍是用户显式动作）。
    act(() => useAppStore.setState({ activeId: "sess-1" }));
    expect(screen.queryByText("SUB")).toBeNull();
    r.unmount();
  });

  it("跟着工作区的标签不受影响（它们不跟对话走）", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    openFiles();
    openFile("a.ts");
    act(() => useAppStore.setState({ activeId: "sess-2" }));
    expect(screen.getByText("FILES")).toBeInTheDocument();
    expect(screen.getByText("FILE-TAB a.ts")).toBeInTheDocument();
  });
});

describe("RightSidebar 桌面全屏与分栏", () => {
  function setViewport(width: number) {
    Object.defineProperty(window, "innerWidth", { value: width, configurable: true, writable: true });
  }

  beforeEach(() => {
    setViewport(1400);
  });

  it("全屏铺满视口，再点一次恢复停靠宽度", () => {
    const onClose = vi.fn();
    render(<RightSidebar cwd="/w" onClose={onClose} />);
    const aside = () => screen.getByLabelText("工作区侧栏");

    fireEvent.click(screen.getByRole("button", { name: "全屏" }));
    expect(aside().className).toContain("fixed inset-0");
    expect(aside().className).toContain("w-full");
    // 全屏时不再有宽度拖动条（宽度不再由用户值决定）。
    expect(screen.getByLabelText("调整侧栏宽度")).toHaveClass("hidden");
    // 偏好落在浏览器本地：重开侧栏仍是全屏。
    expect(localStorage.getItem("ccweb-right-fullscreen")).toBe("1");

    fireEvent.click(screen.getByRole("button", { name: "退出全屏" }));
    expect(aside().className).toContain("w-[var(--right-w)]");
    expect(screen.getByLabelText("调整侧栏宽度")).not.toHaveClass("hidden");
  });

  it("两栏可以同时打开文件面板与一个文件（一边一个）", () => {
    setup();
    openFiles(); // A 栏：文件面板
    split();
    // `splitOff` 把焦点交给 B 栏，而 B 栏停在开始页：这一边开文件标签。
    // A 栏的文件面板不受影响。
    openFile("a.ts");

    expect(screen.getByText("FILES").closest("div.hidden")).toBeNull();
    expect(screen.getByText("FILE-TAB a.ts").closest("div.hidden")).toBeNull();
  });

  it("同一个面板也能两栏各开一份，关栏时重复的那份丢掉", () => {
    setup();
    openFiles(); // A 栏：文件
    split();
    openFiles(); // B 栏：再来一份

    expect(screen.getAllByText("FILES")).toHaveLength(2);
    for (const node of screen.getAllByText("FILES")) {
      expect(node.closest("div.hidden")).toBeNull();
    }

    // 并回一栏：A 栏已经有文件面板，B 栏那份副本丢掉，只留一份。
    fold();
    expect(screen.queryByRole("separator", { name: "调整两栏宽度" })).toBeNull();
    expect(screen.getAllByText("FILES")).toHaveLength(1);
    expect(screen.getByText("FILES").closest("div.hidden")).toBeNull();
  });

  it("并栏时文件标签只改归属，不重挂", () => {
    setup();
    openFile("a.ts"); // A 栏有标签，分栏后只有 B 栏显示开始页
    split();
    openFile("b.ts"); // B 栏开一个文件标签
    const tab = screen.getByText("FILE-TAB b.ts");

    fold();
    // 同一个 DOM 节点：并栏只改 pane，元素不搬家（重挂等于重读一遍文件）。
    expect(screen.getByText("FILE-TAB b.ts")).toBe(tab);
    expect(screen.getAllByText(/FILE-TAB/)).toHaveLength(2);
  });

  it("窄屏（浮层）下不出现全屏/分栏入口", () => {
    setViewport(900);
    setup();
    expect(screen.queryByRole("button", { name: "分栏" })).toBeNull();
    expect(screen.queryByRole("button", { name: "全屏" })).toBeNull();
  });
});

describe("文件标签", () => {
  beforeEach(() => {
    localStorage.clear();
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("两个文件并排成两个标签，点回来能切", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/a.ts", seq: 1 } });
    });
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/b.ts", seq: 2 } });
    });
    const a = screen.getByRole("button", { name: "a.ts" });
    const b = screen.getByRole("button", { name: "b.ts" });
    expect(a).toBeInTheDocument();
    expect(b).toBeInTheDocument();
    // 后开的那个是当前标签
    expect(b.getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(a);
    expect(a.getAttribute("aria-pressed")).toBe("true");
    expect(b.getAttribute("aria-pressed")).toBe("false");
  });

  // 同一个文件再点一次不该开第二个标签（否则从对话里连点同一行会堆出一串重复）。
  it("同一个文件再点只切回已开着的那个", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/a.ts", seq: 1 } });
    });
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/b.ts", seq: 2 } });
    });
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "src/a.ts", seq: 3 } });
    });
    expect(screen.getAllByRole("button", { name: "a.ts" })).toHaveLength(1);
    expect(screen.getByRole("button", { name: "a.ts" }).getAttribute("aria-pressed")).toBe("true");
  });

  // 工具卡片里的路径是绝对路径，而 /api/fs/file 只收工作区内相对写法。
  it("绝对路径按工作区折成相对路径再存进标签", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "/w/src/a.ts", seq: 1 } });
    });
    expect(screen.getByRole("button", { name: "a.ts" })).toBeInTheDocument();
    expect(screen.getByText(/FILE-TAB src\/a\.ts/)).toBeInTheDocument();
  });

  // 路径正好等于工作区根时，折出来的相对写法是 `.`——那是目录，`/api/fs/file` 读不了，
  // 开出来是一个报错的空标签。当成「没有目标」丢掉，开始页照旧。
  it("路径就是工作区根时不开标签（那是目录，读不出文件）", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "/w", seq: 1 } });
    });
    expect(screen.queryByText(/FILE-TAB/)).toBeNull();
    expect(screen.getByText("开始")).toBeInTheDocument();
  });
});

describe("关掉文件标签之后再点仍能打开", () => {
  // 用户报过：关一次文件标签，思维链里的路径就多要点一次。根因是请求 `seq` 在消费
  // 之后从 1 重新开始，而 `handledOpenFile` 还留着上次那个更大的值。
  beforeEach(() => {
    localStorage.clear();
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
  });

  it("反复开、关同一个文件，每一次点击都生效", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    for (let i = 0; i < 3; i += 1) {
      act(() => {
        useSidebarStore.getState().requestOpenFile("src/a.ts");
      });
      expect(screen.getByText(/FILE-TAB src\/a\.ts/)).toBeInTheDocument();
      fireEvent.click(screen.getByRole("button", { name: "关闭 a.ts" }));
      expect(screen.queryByText(/FILE-TAB/)).toBeNull();
    }
  });
});

// 分栏（对齐 DSH 的 Split / Fullscreen）：两栏各自一排标签，元素不搬家。
// 这一组只盯**文件标签**——它是这一版新加的，而「同一个文件只该有一个标签」这条
// 规则在多栏下最容易破：id 不带栏后缀，靠 `openFileTab` 的「已经开着就切过去」去重。
describe("RightSidebar 分栏与文件标签", () => {
  beforeEach(() => {
    localStorage.clear();
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
    // 分栏要面板宽度 ≥ 560，而宽度是 clamp(视口) 出来的：把视口撑够。
    Object.defineProperty(window, "innerWidth", { value: 1600, configurable: true });
  });

  it("两栏各开一个文件，并栏后两个标签都还在（只改归属）", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "a.ts", seq: 1 } });
    });
    fireEvent.click(screen.getByLabelText("分栏"));
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "b.ts", seq: 2 } });
    });
    expect(screen.queryAllByText(/FILE-TAB/).map((n) => n.textContent)).toEqual([
      "FILE-TAB a.ts",
      "FILE-TAB b.ts",
    ]);

    fireEvent.click(screen.getByLabelText("关闭这一栏"));
    // 两个文件都留着：并栏只是把 B 栏的标签改到 A 栏，不是丢掉一半。
    expect(screen.queryAllByText(/FILE-TAB/).map((n) => n.textContent)).toEqual([
      "FILE-TAB a.ts",
      "FILE-TAB b.ts",
    ]);
  });

  // 同一个文件重复打开只切过去——这条在分栏下更要紧：两栏各开一次的话，并栏之后
  // 会出现两个标题一模一样的标签，用户分不清点哪个，而它们其实是同一个路径。
  it("同一个文件在另一栏再点一次，只切过去、不重复开标签", () => {
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "a.ts", seq: 1 } });
    });
    fireEvent.click(screen.getByLabelText("分栏"));
    act(() => {
      useSidebarStore.setState({ openRequest: { path: "a.ts", seq: 2 } });
    });
    expect(screen.getAllByRole("button", { name: "a.ts" })).toHaveLength(1);
    expect(screen.getAllByText("FILE-TAB a.ts")).toHaveLength(1);
  });

  // 分栏状态也进存档：刷新之后两栏与各自的选中项要回来（终端仍然只是新 shell）。
  it("分栏状态随存档恢复", () => {
    localStorage.setItem(
      "ccweb-right-tabs",
      JSON.stringify({
        cwd: "/w",
        tabs: [
          { id: "files-a", kind: "files", label: "文件", pane: "a" },
          { id: "file-1", kind: "file", label: "a.ts", pane: "b", path: "a.ts" },
        ],
        activeA: "files-a",
        activeB: "file-1",
        split: true,
      }),
    );
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByText("FILES")).toBeInTheDocument();
    expect(screen.getByText("FILE-TAB a.ts")).toBeInTheDocument();
    // 恢复出来仍是分栏：两栏都有标签，分栏按钮因此变成「关闭这一栏」。
    expect(screen.getByLabelText("关闭这一栏")).toBeInTheDocument();
  });

  // 只有一栏有标签时不接分栏：接回来是一个空着的右栏，用户还得手动并回去。
  it("存档里只有一栏的标签时不接分栏", () => {
    localStorage.setItem(
      "ccweb-right-tabs",
      JSON.stringify({
        cwd: "/w",
        tabs: [{ id: "files-a", kind: "files", label: "文件", pane: "a" }],
        activeA: "files-a",
        activeB: "",
        split: true,
      }),
    );
    render(<RightSidebar cwd="/w" onClose={() => {}} />);
    expect(screen.getByText("FILES")).toBeInTheDocument();
    expect(screen.queryByLabelText("关闭这一栏")).toBeNull();
    expect(screen.getByLabelText("分栏")).toBeInTheDocument();
  });
});

// 标签拖拽重排：Pointer Events（手机上没有 dragstart），鼠标越过 5px 阈值起拖，
// 触摸先长按 400ms（标签条本身是横向滚动容器，一按上就抢会毁掉横滑）。
// 落位只在松手那一刻发生；拖动中只有一条提示线。
describe("标签拖拽重排", () => {
  beforeEach(() => {
    localStorage.clear();
    useSidebarStore.setState({ openRequest: null, cwd: "/w" });
    useAppStore.setState({ subagentView: null, activeId: "sess-1" });
    Object.defineProperty(window, "innerWidth", { value: 1600, configurable: true, writable: true });
    vi.useRealTimers();
  });

  /**
   * jsdom 不做布局：每条标签条都是 `0..stripWidth`，栏内每个标签 100 宽、按栏内
   * 顺序排在 idx*100 处（**按所属那一条标签条分别算**：分栏时两栏各从 0 起，
   * 否则 A 栏的标签会把 B 栏的坐标挤到右边去）。
   */
  function stubLayout(stripWidth = 600, tabWidth = 100) {
    const rect = (left: number, width: number) =>
      ({ left, right: left + width, width, top: 0, bottom: 40, height: 40, x: left, y: 0, toJSON: () => ({}) }) as DOMRect;
    const original = Element.prototype.getBoundingClientRect;
    Element.prototype.getBoundingClientRect = function (this: Element) {
      if (this.matches(".dsh-scroll-none")) return rect(0, stripWidth);
      const strip = this.closest?.(".dsh-scroll-none");
      const tabs = strip ? [...strip.querySelectorAll("[data-tab-id]")] : [];
      const at = tabs.indexOf(this);
      return at < 0 ? rect(0, 0) : rect(at * tabWidth, tabWidth);
    };
    return () => {
      Element.prototype.getBoundingClientRect = original;
    };
  }

  function tabOrder(): string[] {
    // 拖动中的提示线也是一颗 `<span data-tab-caret>`，按 data-tab-id 取才是标签顺序。
    return [...document.querySelectorAll("[data-tab-id]")].map((el) => el.getAttribute("data-tab-id") ?? "");
  }

  const tabEl = (name: RegExp) => screen.getByRole("button", { name }).parentElement as HTMLElement;

  it("鼠标拖动换顺序，松手才落位", () => {
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles(); // files-a
      openFile("a.ts"); // file-1
      expect(tabOrder()).toEqual(["files-a", "file-1"]);

      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 1, button: 0, buttons: 1, clientX: 10, clientY: 20, pointerType: "mouse" });
      // 阈值之内：还只是「按下」，不画提示线、不动顺序
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 12, clientY: 20 });
      expect(document.querySelector("[data-tab-caret]")).toBeNull();
      expect(tabOrder()).toEqual(["files-a", "file-1"]);

      // 越过 file-1 的中线（150）：插到它后面
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 180, clientY: 20 });
      expect(document.querySelector("[data-tab-caret]")).not.toBeNull();
      // 拖动中顺序不变（松手才落位）
      expect(tabOrder()).toEqual(["files-a", "file-1"]);

      fireEvent.pointerUp(from, { pointerId: 1, clientX: 180, clientY: 20 });
      expect(tabOrder()).toEqual(["file-1", "files-a"]);
      expect(document.querySelector("[data-tab-caret]")).toBeNull();

      // 新顺序落盘：刷新页面接回来的还是拖过的这一份。
      const saved = JSON.parse(localStorage.getItem("ccweb-right-tabs") ?? "{}") as { tabs?: { id: string }[] };
      expect(saved.tabs?.map((tab) => tab.id)).toEqual(["file-1", "files-a"]);
    } finally {
      restore();
    }
  });

  it("拖到标签条之外松手不改顺序", () => {
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles();
      openFile("a.ts");
      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 1, button: 0, buttons: 1, clientX: 10, clientY: 20, pointerType: "mouse" });
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 180, clientY: 20 });
      // 拖到下面的面板上（y 远超标签行）：没有落点
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 180, clientY: 400 });
      expect(document.querySelector("[data-tab-caret]")).toBeNull();
      fireEvent.pointerUp(from, { pointerId: 1, clientX: 180, clientY: 400 });
      expect(tabOrder()).toEqual(["files-a", "file-1"]);
    } finally {
      restore();
    }
  });

  // 点一下切标签不能被拖拽吞掉：位移不到阈值就松手，仍是一次点击。
  it("没越过阈值的一次点击照旧切标签", () => {
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles();
      openFile("a.ts"); // file-1 是当前标签
      const files = tabEl(/^文件$/);
      fireEvent.pointerDown(files, { pointerId: 1, button: 0, buttons: 1, clientX: 10, clientY: 20, pointerType: "mouse" });
      fireEvent.pointerUp(files, { pointerId: 1, clientX: 10, clientY: 20 });
      fireEvent.click(screen.getByRole("button", { name: /^文件$/ }));
      expect(screen.getByRole("button", { name: /^文件$/ }).getAttribute("aria-pressed")).toBe("true");
    } finally {
      restore();
    }
  });

  // 触摸：先长按 400ms 才「拿起来」。不加这一条的话，手指按在标签行上下滑会被当成拖拽，
  // 而标签条本身是横向滚动容器——标签一多就再也不动横滑了。
  it("触摸要先长按：手指先滑走就按横滑处理，不进入拖拽", () => {
    vi.useFakeTimers();
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles();
      openFile("a.ts");
      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 2, buttons: 1, clientX: 10, clientY: 20, pointerType: "touch" });
      // 手指立刻横滑 30px：取消长按
      fireEvent.pointerMove(from, { pointerId: 2, buttons: 1, clientX: 40, clientY: 20, pointerType: "touch" });
      act(() => {
        vi.advanceTimersByTime(600);
      });
      // 之后拖到 file-1 后面也不该有提示线（长按已经被取消）
      fireEvent.pointerMove(from, { pointerId: 2, buttons: 1, clientX: 180, clientY: 20, pointerType: "touch" });
      expect(document.querySelector("[data-tab-caret]")).toBeNull();
      fireEvent.pointerUp(from, { pointerId: 2, clientX: 180, clientY: 20 });
      expect(tabOrder()).toEqual(["files-a", "file-1"]);
    } finally {
      restore();
      vi.useRealTimers();
    }
  });

  it("触摸长按到点之后可以拖（带震动回执）", () => {
    vi.useFakeTimers();
    const vibrate = vi.fn();
    Object.defineProperty(navigator, "vibrate", { value: vibrate, configurable: true });
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles();
      openFile("a.ts");
      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 2, buttons: 1, clientX: 10, clientY: 20, pointerType: "touch" });
      act(() => {
        vi.advanceTimersByTime(450);
      });
      expect(vibrate).toHaveBeenCalled();
      fireEvent.pointerMove(from, { pointerId: 2, buttons: 1, clientX: 180, clientY: 20, pointerType: "touch" });
      expect(document.querySelector("[data-tab-caret]")).not.toBeNull();
      fireEvent.pointerUp(from, { pointerId: 2, clientX: 180, clientY: 20 });
      expect(tabOrder()).toEqual(["file-1", "files-a"]);
    } finally {
      restore();
      delete (navigator as { vibrate?: unknown }).vibrate;
      vi.useRealTimers();
    }
  });

  // 落点还是自己左右两个缝隙时不该画线：那是「松手不会有任何变化」的地方，
  // 画出来等于预告一件不会发生的事（dsh 的 hitTest 同样返回 undefined）。
  it("落点等于自己原位时不画提示线", () => {
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles();
      openFile("a.ts");
      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 1, button: 0, buttons: 1, clientX: 90, clientY: 20, pointerType: "mouse" });
      // 拖到 40（第一个标签中线之前）→ 插槽 0，就是它自己那格
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 40, clientY: 20 });
      expect(document.querySelector("[data-tab-caret]")).toBeNull();
      // 再拖到 90（插槽 1，它自己右边那个缝隙）→ 还是原位
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 90, clientY: 20 });
      expect(document.querySelector("[data-tab-caret]")).toBeNull();
      fireEvent.pointerUp(from, { pointerId: 1, clientX: 90, clientY: 20 });
      expect(tabOrder()).toEqual(["files-a", "file-1"]);
    } finally {
      restore();
    }
  });

  // 分栏时两栏各一条标签条：落点只在被拖那一栏里算。window 上的监听只挂一次，
  // 若把挂载那一刻的 `splitActive` 钉死在里面，「先分栏、再拖」就会按「没有分栏」
  // 去算——两栏的标签被当成同一排。
  it("分栏之后拖动仍只动自己那一栏", () => {
    const restore = stubLayout(260, 100);
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles(); // A 栏：files-a
      split(); // B 栏停在开始页，焦点也交给 B 栏
      openFile("x.ts"); // B 栏：file-1
      openFile("y.ts"); // B 栏：file-2
      expect(tabOrder()).toEqual(["files-a", "file-1", "file-2"]);

      const from = tabEl(/^x\.ts$/);
      fireEvent.pointerDown(from, { pointerId: 1, button: 0, buttons: 1, clientX: 10, clientY: 20, pointerType: "mouse" });
      // 拖到 B 栏第二个标签之后
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 180, clientY: 20 });
      fireEvent.pointerUp(from, { pointerId: 1, clientX: 180, clientY: 20 });

      // A 栏的文件面板标签没被卷进来：B 栏自己换了顺序，A 栏仍是 files-a
      expect(tabOrder()).toEqual(["files-a", "file-2", "file-1"]);
    } finally {
      restore();
    }
  });

  // 拖动后浏览器还会补一次 click：那一下只该结束拖拽，不切标签。
  it("拖动松手补的那次 click 不切标签", () => {
    const restore = stubLayout();
    try {
      render(<RightSidebar cwd="/w" onClose={() => {}} />);
      openFiles(); // files-a（当前选中）
      openFile("a.ts"); // file-1
      const from = tabEl(/^文件$/);
      fireEvent.pointerDown(from, { pointerId: 1, button: 0, buttons: 1, clientX: 10, clientY: 20, pointerType: "mouse" });
      fireEvent.pointerMove(from, { pointerId: 1, buttons: 1, clientX: 180, clientY: 20 });
      fireEvent.pointerUp(from, { pointerId: 1, clientX: 180, clientY: 20 });
      fireEvent.click(screen.getByRole("button", { name: /^文件$/ }));
      // file-1 仍是当前标签（松手补的那次 click 被吞掉）
      expect(screen.getByRole("button", { name: "a.ts" }).getAttribute("aria-pressed")).toBe("true");
    } finally {
      restore();
    }
  });
});
