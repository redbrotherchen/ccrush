import { describe, expect, it } from "vitest"
import { RAIL_MIN_TURNS, chatColumnClass, showsTurnRail } from "./chatWidth"
import type { Item } from "./model"
// 读源码用 `?raw`：项目故意不引 `@types/node`（见 vite-env.d.ts 与
// fallbackDiag.test.ts 同样的取舍），`node:fs` 会让 tsc --noEmit 报 TS2591。
import CHATPANE_SRC from "../components/chat/ChatPane.tsx?raw"
import MESSAGELIST_SRC from "../components/chat/MessageList.tsx?raw"
import COMPOSER_SRC from "../components/chat/Composer.tsx?raw"

const user = (id: string): Item => ({ id, seq: 0, ts: 0, kind: "user", text: id }) as Item
const items = (n: number): Item[] => Array.from({ length: n }, (_, i) => user(`u${i}`))

describe("chatColumnClass", () => {
  it("正文与输入框共用：居中 + 夹宽 + 留白在同一个盒子里", () => {
    const cls = chatColumnClass()
    expect(cls).toContain("mx-auto")
    expect(cls).toContain("w-full")
    expect(cls).toContain("min-w-0")
    expect(cls).toContain("max-w-[820px]")
    // 留白必须与 max-w 同盒：以前正文含、输入框不含，两者净宽差 48px，右缘错开。
    expect(cls).toContain("px-4")
    expect(cls).toContain("md:px-6")
  })

  it("用视口断点放宽，聊天区不许挂容器查询锚点", () => {
    const cls = chatColumnClass()
    expect(cls).toContain("lg:max-w-[900px]")
    expect(cls).toContain("xl:max-w-[1000px]")
    expect(cls).toContain("2xl:max-w-[1120px]")
    // `@container` 编译出的 `container-type: inline-size` 隐含 `contain: layout`，
    // 与消息行的 `content-visibility: auto` 叠加会让长列表纵向重复绘制（手机上
    // 表现为「撕裂成上下两半」，实测踩过）。对齐靠的是两侧同一份类名，不是断点类型。
    expect(cls).not.toMatch(/@container|@min-\[/)
  })

  it("刻度让位只在 md 以上生效，且随 rail 开关", () => {
    expect(chatColumnClass({ rail: true })).toContain("md:pr-10")
    expect(chatColumnClass({ rail: false })).not.toContain("pr-10")
    // 靠 `md:` 前缀压过 `md:px-6` 的右半边，所以基础档不能出现裸 pr-10。
    expect(chatColumnClass({ rail: true })).not.toMatch(/(^|\s)pr-10/)
  })
})

describe("showsTurnRail", () => {
  it("阈值与 MessageList 画刻度的一致", () => {
    expect(RAIL_MIN_TURNS).toBe(2)
    expect(showsTurnRail(items(1))).toBe(false)
    expect(showsTurnRail(items(2))).toBe(true)
    expect(showsTurnRail(items(5))).toBe(true)
  })

  it("插话不算一轮，不会单独触发让位", () => {
    const withInterjection = [
      user("u1"),
      { id: "i1", seq: 1, ts: 0, kind: "user", text: "插一句", interjected: true },
    ] as Item[]
    expect(showsTurnRail(withInterjection)).toBe(false)
  })

  it("空列表不炸", () => {
    expect(showsTurnRail([])).toBe(false)
  })
})

/**
 * 守卫：`//` 注释不许写在 JSX 的**子节点位置**。
 *
 * 在开标签的属性之间 `//` 是合法注释（词法阶段跳过），但落在子节点位置（上一个
 * 元素之后、下一个元素之前）时它是**字面文本**，会原样渲染到页面上。`tsc --noEmit`
 * 和 vite 构建都不报错——它是合法 JSX，只是语义完全错了。
 *
 * 实际踩过：往聊天区顶部塞进几行中文说明，窄视口下换行成块，页面看起来「撕裂成
 * 上下两半」。要么写成 JSX 注释，要么移到标签之外。
 *
 * 读源码用 `?raw` 而不是 `node:fs`：项目故意不引 `@types/node`（见 `vite-env.d.ts`
 * 与 `fallbackDiag.test.ts` 同样的取舍）。
 */
describe("`//` 注释不得出现在 JSX 子节点位置", () => {
  const sources: Array<[string, string]> = [
    ["ChatPane.tsx", CHATPANE_SRC],
    ["MessageList.tsx", MESSAGELIST_SRC],
    ["Composer.tsx", COMPOSER_SRC],
  ]

  it.each(sources)("%s", ([, src]) => {
    const lines = src.split("\n")
    const bad: string[] = []
    for (let i = 1; i < lines.length; i++) {
      const cur = lines[i].trim()
      const prev = lines[i - 1].trim()
      // 前一行是完整的 JSX 元素行（以 `<` 开头、以 `>` 收尾），当前行是 `//`：
      // 那就是子节点位置，这段文字会被渲染出来。
      if (cur.startsWith("//") && /^</.test(prev) && prev.endsWith(">")) {
        bad.push(`第 ${i + 1} 行：${cur.slice(0, 44)}`)
      }
    }
    expect(bad).toEqual([])
  })

  it("启发式确实有效（能抓到被渲染的注释形态）", () => {
    const broken = [
      "  return (",
      "    <div className=\"x\">",
      "    // 这段会被当成正文渲染出来",
      "    <p>内容</p>",
      "    </div>",
    ].join("\n")
    const lines = broken.split("\n")
    const hits: string[] = []
    for (let i = 1; i < lines.length; i++) {
      const cur = lines[i].trim()
      const prev = lines[i - 1].trim()
      if (cur.startsWith("//") && /^</.test(prev) && prev.endsWith(">")) hits.push(cur)
    }
    expect(hits).toHaveLength(1)
  })

  it("属性之间的 // 注释是合法的，不该误报", () => {
    const ok = [
      "      <div",
      "        ref={scroller}",
      "        // 这是属性之间的注释，词法阶段被跳过",
      "        className=\"x\"",
      "      >",
    ].join("\n")
    const lines = ok.split("\n")
    const hits: string[] = []
    for (let i = 1; i < lines.length; i++) {
      const cur = lines[i].trim()
      const prev = lines[i - 1].trim()
      if (cur.startsWith("//") && /^</.test(prev) && prev.endsWith(">")) hits.push(cur)
    }
    expect(hits).toHaveLength(0)
  })
})
