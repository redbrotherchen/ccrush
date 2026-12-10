// 「设置 → IM消息」的调用层。
//
// 凭据存在后端的 `.security.json`（0600），**不经过 crushrc**：那份文件会被读进
// 模型上下文，密钥写在那里等于直接喂给模型。
//
// 两个要点：
//  1. 后端返回的**只有掩码**（`****` + 尾四位），前端永远拿不到真值；
//  2. 保存时把掩码原样回传表示「这一项没改」，后端据此保留原值。所以保存可以
//     整表提交，不用自己算 diff——改了哪个字段就只覆盖哪个。

import { apiFetch } from "../lib/runtime";

/** 六个渠道的标识；与 `im-proto/<渠道>` 包名、后端 `.security.json` 的键一致。 */
export type ImChannelKey = "feishu" | "dingtalk" | "wecom" | "qqbot" | "weixin" | "webhook";

/** 一个渠道的字段表：字段名 → 值（真值只会是掩码，见文件头）。 */
export type ImChannelValues = Record<string, string>;

export type ImSecurityPayload = {
  /** 已配置的渠道 → 字段 → 掩码值。没配的渠道不出现。 */
  channels: Partial<Record<ImChannelKey, ImChannelValues>>;
  /** 存储文件的绝对路径，便于排障时告诉用户去哪看。 */
  path?: string;
};

/** 读一次已保存的渠道配置（全是掩码）。 */
export function fetchImSecurity(): Promise<ImSecurityPayload> {
  return apiFetch<ImSecurityPayload>("/api/security");
}

/**
 * 保存渠道配置。
 *
 * 传进来的掩码会被后端识别成「没改」，所以调用方不需要区分「用户真改了这个字段」
 * 与「只是把读到的掩码又提交了一遍」。
 */
export function saveImSecurity(
  channels: Partial<Record<ImChannelKey, ImChannelValues>>,
): Promise<{ ok: boolean; channels: ImSecurityPayload["channels"] }> {
  return apiFetch("/api/security", {
    method: "PUT",
    body: JSON.stringify(channels),
  });
}

// ---- IM 消息桥的运行状态 ----
//
// 与上面的凭据是两件事：凭据是「配了什么」，这里是「跑起来没有」。
// 分开的理由：只配了凭据但没启动是常见状态，界面要能区分「没配」和「没开」。

/** 一个渠道的运行状态。 */
export type ImChannelRuntime = {
  /** 渠道标识。 */
  channel: ImChannelKey;
  /** 能不能把回复发出去。false 表示只能收不能回（该渠道尚未实现发送）。 */
  reply_ready: boolean;
  /** 是否已启用（凭据齐全、构造成功）。配置不全时为 false。 */
  active: boolean;
  /** 构造失败或运行出错的原因。 */
  error?: string;
  /** 最近一次收发错误。 */
  last_error?: string;
};

export type ImRuntimePayload = {
  /** 桥是否在跑。 */
  running: boolean;
  /** 各渠道状态。 */
  channels: ImChannelRuntime[];
  /** 正在等 agent 回复的轮次数。 */
  pending: number;
  /** 每个渠道已绑定的对端数量（不含 peer id）。 */
  sessions: Partial<Record<ImChannelKey, number>>;
  /** 会话映射文件的路径，便于排障。 */
  path?: string;
};

/** 读桥接状态。 */
export function fetchImRuntime(): Promise<ImRuntimePayload> {
  return apiFetch<ImRuntimePayload>("/api/im/status");
}

/**
 * 启停桥接。
 *
 * 用 POST 而不是 GET：启停有副作用，GET 会被链接预取、图片标签误触发。
 */
export function controlImBridge(op: "start" | "stop" | "reload"): Promise<ImRuntimePayload> {
  return apiFetch<ImRuntimePayload>(`/api/im/${op}`, { method: "POST" });
}
