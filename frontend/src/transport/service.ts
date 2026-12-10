// 「设置 → 服务」的调用层。
//
// 后端的 pid 文件与进程控制逻辑只在包的 `cmd/main` 里有一份，前端能做的只有三件事：
// 查状态、请后端执行一个动作、读日志。动作名走白名单，路径与 pid 一律由后端自己
// 从固定规则推导——这里**绝不传路径、绝不传 pid**。

import { apiFetch } from "../lib/runtime";
import type { ServiceActionReply, ServiceStatus } from "./types";

/**
 * 允许的三个动作；与后端 `engineAction` 白名单一一对应。
 *
 * 没有 restart：重启 ccrush 自己会让发起请求的连接先断，随后启动步骤永远
 * 跑不到（子进程随请求 ctx 一起被杀）。重启请走应用中心或 systemctl。
 */
export type ServiceAction = "start" | "stop" | "reload";

/** 查一次状态。失败时抛错，由调用方决定是否显示。 */
export function fetchServiceStatus(): Promise<ServiceStatus> {
  return apiFetch<ServiceStatus>("/api/service/status");
}

/**
 * 执行一个动作。
 *
 * 失败时后端回 500 且带 `error`，`apiFetch` 会抛出带该文案的错误——保留它，因为
 * 「重载失败」后面往往跟着脚本的原话，那是唯一能定位问题的东西。
 */
export async function runServiceAction(action: ServiceAction): Promise<ServiceActionReply> {
  return apiFetch<ServiceActionReply>(`/api/service/${action}`, { method: "POST" });
}

/** 读某个进程最近的日志。`name` 只接受 ccrush / crush。 */
export function fetchServiceLogs(name: "ccrush" | "crush", lines = 200): Promise<{
  name: string;
  path: string;
  lines: string[];
  error?: string;
}> {
  return apiFetch(`/api/service/logs?name=${name}&lines=${lines}`);
}
