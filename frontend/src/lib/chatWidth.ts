/**
 * 对话列的宽度与留白：正文与输入框的唯一真源。
 *
 * 输入框与正文是同一个父容器（`ChatPane` 根 div）的两个子块，可用宽度恒等，
 * 所以两边写**同一份类名**就必然同步缩放：开右侧栏、4:3 窄屏、手机上两者一起
 * 收窄，宽屏时一起放宽，不需要额外感知侧栏状态。
 *
 * 这里刻意**不用容器查询**（`@container`）：`container-type: inline-size` 隐含
 * `contain: layout`，而聊天区每条消息行都带 `content-visibility: auto`（同样
 * 隐含 paint containment，`Dialog.tsx` 顶部就记着它破坏祖先定位的坑）。两者叠加
 * 会让长列表在 Chromium 上纵向重复绘制——手机上表现为「页面撕裂成上下两半」。
 * 视口断点没有这个问题，而对齐本来也不依赖断点类型。
 *
 * 错位的真正来源只是**留白模型不一致**：以前正文的 `max-w-[820px]` 盒子里含左右
 * 各 24px 内边距（净宽 772），输入框的 820 不含（留白挂在 ChatPane 外层），于是
 * 输入卡比正文净宽多出 48px，右缘明显错开。现在两侧的盒子与留白都出自下面这
 * 一个函数，外层不再另给一份 `px`。
 */
import { turnsOf } from "./turns"
import type { Item } from "./model"

/**
 * 轮次刻度出现的最小轮数。
 *
 * 画刻度、隐藏原生滚动条、给正文与输入框让出同一条沟槽，三处共用它；
 * 只让一边就会错位。
 */
export const RAIL_MIN_TURNS = 2

/**
 * 正文列宽度 + 左右留白 + 居中。
 *
 * - 基础档 820px 按 13 寸笔记本定；随视口逐级放宽（900 / 1000 / 1120），宽屏上
 *   代码块与表格少被逼着横向滚动。列比档位窄时 `w-full` 自动收缩到列宽，所以
 *   开右侧栏、窄屏、手机都不会溢出，正文与输入框始终同宽同缘。
 * - `rail`：刻度出现时把右侧留白从 24px 抬到 40px（`md:pr-10` 覆盖 `md:px-6`
 *   的右半边）。刻度只在 md 以上画（手机上那 20px 是从正文里硬挤出来的），
 *   让位也只在 md 以上生效。**两侧要同时让**，判据见 `showsTurnRail`。
 */
export function chatColumnClass(opts: { rail?: boolean } = {}): string {
  const { rail = false } = opts
  return [
    "mx-auto w-full min-w-0 max-w-[820px] px-4 md:px-6",
    "lg:max-w-[900px] xl:max-w-[1000px] 2xl:max-w-[1120px]",
    rail ? "md:pr-10" : "",
  ]
    .filter(Boolean)
    .join(" ")
}

/**
 * 这一列现在该不该给轮次刻度让位。
 *
 * 判据必须与 `MessageList` 内部画刻度用的完全一致，所以抽在这里：输入框那侧
 * 也要让出同一条沟槽，不能在 ChatPane 里再抄一遍 `>= 2`。`turnsOf` 是轮次锚点
 * 的唯一入口（见 AGENTS.md：它的消费方一个都不能漏），这里只是多接一个读方。
 */
export function showsTurnRail(items: Item[]): boolean {
  return turnsOf(items).length >= RAIL_MIN_TURNS
}
