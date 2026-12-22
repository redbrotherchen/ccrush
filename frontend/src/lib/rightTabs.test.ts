import { beforeEach, describe, expect, it } from "vitest";
import {
  loadRightTabs,
  maxFileSeq,
  moveTabTo,
  parseRightTabs,
  restoreTabs,
  saveRightTabs,
  tabInsertSlot,
  type RightTabsState,
} from "./rightTabs";

const label = (kind: string) => (kind === "files" ? "文件" : "");

function state(over: Partial<RightTabsState> = {}): RightTabsState {
  return {
    cwd: "/w",
    tabs: [{ id: "files-a", kind: "files", label: "文件", pane: "a" }],
    activeA: "files-a",
    activeB: "",
    split: false,
    ...over,
  };
}

describe("parseRightTabs", () => {
  it("认不出的根结构直接丢弃", () => {
    expect(parseRightTabs(null)).toBeNull();
    expect(parseRightTabs("x")).toBeNull();
    // 没有 cwd 的存档没有意义：它不知道该还原到哪个工作区。
    expect(parseRightTabs({ tabs: [] })).toBeNull();
  });

  it("id 与标题按 kind + pane 重建，不照抄存档里的串", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { id: "someone-else", kind: "files", label: "Files", pane: "b" },
        { id: "whatever", kind: "subagent", label: "research", pane: "a", sessionId: "s1", agentId: "a1" },
      ],
      activeA: "whatever",
      activeB: "",
      split: false,
    })!;
    // 两条的 id 都由 kind + pane（子代理再带 id 字段）重算，存档里那串不作数。
    expect(parsed.tabs.map((tab) => tab.id)).toEqual(["files-b", "sub-s1-a1-a"]);
    // 标题由调用方按当前语言补（存档里那份可能是切语言之前的）。
    expect(parsed.tabs[0].label).toBe("");
  });

  it("丢掉不认识的 kind / pane，去掉重复项", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { kind: "wat", pane: "a" },
        { kind: "files", pane: "c" },
        { kind: "files", pane: "a" },
        { kind: "files", pane: "a" },
      ],
    })!;
    expect(parsed.tabs.map((tab) => tab.id)).toEqual(["files-a"]);
  });

  /**
   * 已下线的三种标签必须**在 parse 阶段就消失**，而不是留到渲染时才发现没分支。
   *
   * 老版本用户的 localStorage 里躺着 git / terminal / trace 条目。若只删 TS 类型
   * 而 `KINDS` 白名单还认它们，这些条目会被解析出来、拿不到标题、又落进任何渲染
   * 分支——用户得到的是几个点了什么都看不到的空标签。这条测试就是那个保证。
   */
  it("旧存档里的 Git / 终端 / 轨迹条目一并丢掉", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { id: "files-a", kind: "files", label: "文件", pane: "a" },
        { id: "git-a", kind: "git", label: "Git", pane: "a" },
        { id: "term-1", kind: "terminal", label: "bash", pane: "a" },
        { id: "trace-a", kind: "trace", label: "轨迹", pane: "a" },
      ],
      // 激活项原本指向被丢掉的终端标签：回落到开始页，而不是指向不存在的 id。
      activeA: "term-1",
      activeB: "",
      split: false,
    })!;
    expect(parsed.tabs.map((tab) => tab.id)).toEqual(["files-a"]);
    expect(parsed.activeA).toBe("");
  });

  it("子代理标签必须带 sessionId 与 agentId", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { kind: "subagent", pane: "a", sessionId: "s1", agentId: "a1", label: "research" },
        { kind: "subagent", pane: "a", sessionId: "s1" },
      ],
    })!;
    expect(parsed.tabs).toHaveLength(1);
    expect(parsed.tabs[0]).toMatchObject({ id: "sub-s1-a1-a", sessionId: "s1", agentId: "a1" });
  });

  it("激活项必须指向这一栏里真实存在的标签", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [{ kind: "files", pane: "a" }],
      activeA: "files-b",
      activeB: "files-a",
    })!;
    expect(parsed.activeA).toBe("");
    // B 栏里没有这个标签（那条在 a 栏），按开始页处理。
    expect(parsed.activeB).toBe("");
  });
});

describe("存档读写", () => {
  beforeEach(() => localStorage.clear());

  it("cwd 不同就不接：换工作区之后不该把旧目录的一排搬过来", () => {
    saveRightTabs(state());
    expect(loadRightTabs("/w")).not.toBeNull();
    expect(loadRightTabs("/other")).toBeNull();
    // 没有工作区时既不读也不写（那份存档本来就没有意义）。
    expect(loadRightTabs("")).toBeNull();
    saveRightTabs(state({ cwd: "" }));
    expect(localStorage.getItem("ccweb-right-tabs")).not.toBeNull();
    expect(loadRightTabs("")).toBeNull();
  });

  it("坏 JSON 不会把侧栏卡死", () => {
    localStorage.setItem("ccweb-right-tabs", "{oops");
    expect(loadRightTabs("/w")).toBeNull();
  });
});

describe("restoreTabs", () => {
  it("文件面板的标题按当前语言补", () => {
    const saved = state({
      tabs: [
        { id: "files-a", kind: "files", label: "Files", pane: "a" },
        { id: "files-b", kind: "files", label: "Files", pane: "b" },
      ],
    });
    const out = restoreTabs(saved, { activeSession: null, label })!;
    expect(out.tabs.map((tab) => tab.label)).toEqual(["文件", "文件"]);
  });

  it("别的对话的子代理标签不恢复，当前这条的恢复", () => {
    const saved = state({
      tabs: [
        { id: "sub-s1-a1-a", kind: "subagent", label: "s1", pane: "a", sessionId: "s1", agentId: "a1" },
        { id: "sub-s2-a2-a", kind: "subagent", label: "s2", pane: "a", sessionId: "s2", agentId: "a2" },
      ],
    });
    const out = restoreTabs(saved, { activeSession: "s1", label })!;
    expect(out.tabs.map((tab) => tab.sessionId)).toEqual(["s1"]);
  });

  it("当前对话还不知道时先留着（刷新时 bootstrap 是异步的）", () => {
    const saved = state({
      tabs: [{ id: "sub-s1-a1-a", kind: "subagent", label: "s1", pane: "a", sessionId: "s1", agentId: "a1" }],
    });
    expect(restoreTabs(saved, { activeSession: null, label })!.tabs).toHaveLength(1);
  });

  it("一条都不剩时当作没有存档；分栏要两栏都有标签才成立", () => {
    const onlySub = state({
      tabs: [{ id: "sub-s9-a9-a", kind: "subagent", label: "x", pane: "a", sessionId: "s9", agentId: "a9" }],
    });
    expect(restoreTabs(onlySub, { activeSession: "s1", label })).toBeNull();

    const split = restoreTabs(state({ split: true }), { activeSession: null, label })!;
    // 只有 a 栏有标签：接回一个空着的右栏，用户还得手动并回去。
    expect(split.split).toBe(false);
  });

  it("两栏都有标签时把分栏接回来", () => {
    const out = restoreTabs(
      state({
        tabs: [
          { id: "files-a", kind: "files", label: "", pane: "a" },
          { id: "files-b", kind: "files", label: "", pane: "b" },
        ],
        activeA: "files-a",
        activeB: "files-b",
        split: true,
      }),
      { activeSession: null, label },
    )!;
    expect(out.split).toBe(true);
    expect(out.activeB).toBe("files-b");
  });
});

describe("文件标签（一个文件一个）", () => {
  it("路径是这条标签的全部内容：没有路径的存档条目直接丢掉", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { id: "file-1", kind: "file", label: "a.ts", pane: "a", path: "src/a.ts" },
        { id: "file-2", kind: "file", label: "nope", pane: "a" },
        { id: "file-3", kind: "file", label: "b.ts", pane: "a", path: "" },
      ],
      activeA: "file-1",
      activeB: "",
      split: false,
    });
    expect(parsed!.tabs).toHaveLength(1);
    expect(parsed!.tabs[0]).toMatchObject({ id: "file-1", kind: "file", path: "src/a.ts" });
  });

  it("id 必须是 file-<序号> 的形状（存档不可信，认不出就丢掉）", () => {
    const parsed = parseRightTabs({
      cwd: "/w",
      tabs: [
        { id: "hacked-99", kind: "file", label: "x", pane: "b", path: "a/x.ts" },
        { id: "file-3", kind: "file", label: "y", pane: "a", path: "a/y.ts" },
      ],
      activeA: "file-3",
      activeB: "",
      split: false,
    });
    expect(parsed!.tabs).toHaveLength(1);
    expect(parsed!.tabs[0]!.id).toBe("file-3");
  });

  it("续编序号取存档里的最大值", () => {
    expect(
      maxFileSeq([
        { id: "file-2", kind: "file", label: "a", pane: "a", path: "a" },
        { id: "file-11", kind: "file", label: "b", pane: "a", path: "b" },
        { id: "files-a", kind: "files", label: "文件", pane: "a" },
      ]),
    ).toBe(11);
    expect(maxFileSeq([])).toBe(0);
  });

  it("恢复时标题按路径重算（文件名与语言无关）", () => {
    const restored = restoreTabs(
      {
        cwd: "/w",
        tabs: [{ id: "file-1", kind: "file", label: "旧标题", pane: "a", path: "src/main.go" }],
        activeA: "file-1",
        activeB: "",
        split: false,
      },
      { activeSession: null, label },
    );
    expect(restored!.tabs[0]!.label).toBe("main.go");
  });
});

// 标签拖动重排的两个纯函数（与 dsh 的 dockkit 同一条口径：插槽是标签之间的缝隙，
// 按含被拖那一个计数；落位时先摘掉自己再插）。
describe("tabInsertSlot", () => {
  // 三个标签：0..80、80..160、160..240，中线在 40 / 120 / 200。
  const rects = [
    { left: 0, width: 80 },
    { left: 80, width: 80 },
    { left: 160, width: 80 },
  ];

  it("按标签的水平中线判插槽", () => {
    expect(tabInsertSlot(rects, 0)).toBe(0);
    expect(tabInsertSlot(rects, 39)).toBe(0);
    expect(tabInsertSlot(rects, 40)).toBe(1); // 正好压在第一个的中线上 → 它后面
    expect(tabInsertSlot(rects, 119)).toBe(1);
    expect(tabInsertSlot(rects, 200)).toBe(3); // 越过最后一个的中线 → 末尾
    expect(tabInsertSlot(rects, 999)).toBe(3);
  });

  it("没有标签（空栏）时只有第 0 个插槽", () => {
    expect(tabInsertSlot([], 123)).toBe(0);
  });
});

describe("moveTabTo", () => {
  const ids = ["files-a", "sub-a", "file-1"];

  it("往下拖：插槽要减一格（先摘掉自己再找落点）", () => {
    // 把第一个拖到 file-1 右边（插槽 3）：摘掉自己后 file-1 在下标 1，插到它后面 = 2
    expect(moveTabTo(ids, "files-a", 3)).toEqual(["sub-a", "file-1", "files-a"]);
    // 拖到 sub-a 前面（插槽 1）：原位，不变
    expect(moveTabTo(ids, "files-a", 1)).toEqual(ids);
  });

  it("往上拖：插槽直接用（自己那格已经被摘掉了）", () => {
    expect(moveTabTo(ids, "file-1", 0)).toEqual(["file-1", "files-a", "sub-a"]);
    expect(moveTabTo(ids, "sub-a", 0)).toEqual(["sub-a", "files-a", "file-1"]);
  });

  it("插在自己左右两个缝隙上等于没动", () => {
    expect(moveTabTo(ids, "sub-a", 1)).toEqual(ids);
    expect(moveTabTo(ids, "sub-a", 2)).toEqual(ids);
  });

  it("越界的插槽夹回合法区间，认不出的 id 原样返回", () => {
    expect(moveTabTo(ids, "files-a", 99)).toEqual(["sub-a", "file-1", "files-a"]);
    expect(moveTabTo(ids, "files-a", -5)).toEqual(ids);
    expect(moveTabTo(ids, "nope", 2)).toEqual(ids);
  });
});
