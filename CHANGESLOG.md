# ccrush 0.1.13 改动记录

日期：2026-12-09
产物：`ccrush_0.1.13_arm64_nosign.fpk`（33097094 字节）
sha256：`04a88064aa038d5e76082f264146f12095c4e3ff9271041ecebc3fdaafed522f`
设备：192.168.x.x（fnOS / arm64），已安装并运行于 `/vol3`

本次横跨四个仓库目录的改动，按主题分述。

---

## 一、删除 claude 版本管理

**背景**：claude 二进制改为随应用包发布，界面上不再下载或切换版本。原「设置 → 部署」页
的版本管理是唯一持有这套逻辑的地方，整体下线。

### `crush-ui`（后端）
- `main.go`：从 503 占位清单中移除 `/api/claude/status`（`/api/sandbox` 保留，前端仍在探测）。

### `src/claudecode-webui`（前端）
- `frontend/src/store/useAppStore.ts`（-204 行）：删除 8 个 action
  `loadClaudeStatus` / `checkClaudeUpdate` / `installClaude` / `cancelClaudeInstall` /
  `clearClaudeJob` / `deleteClaudeVersion` / `setClaudeActive` / `setClaudeSource`，
  连同接口声明、`claude` / `claudeError` state、`applyEvent` 的 `case "claude.update"`
  分支、系统通道 `onEvent` 过滤里的 `claude.update`。
  **`installSandbox` / `loadSandboxStatus` 保留** —— 仍被 `CliSettings.tsx`、
  `Composer.tsx`、`ChatPane.tsx` 消费。
- `frontend/src/transport/types.ts`：删除 `ClaudeVersion` / `ClaudeJob` / `ClaudeStatus` /
  `ClaudeCheck` 整块类型定义，事件联合类型去掉 `"claude.update"`。
- 删除 `frontend/src/store/claudeUpdate.test.ts`（整文件，只测被删子系统）。
- `frontend/src/store/eventBranches.test.ts`：去掉 `claude: null` 与对应用例。
- 删除 `frontend/src/components/layout/ClaudeInstallPrompt.tsx`（57 行，首屏安装弹窗）。
- `frontend/src/components/layout/Sidebar.tsx`：删除左下角「有新版本可安装」入口
  （`onOpenDeploy` prop、`updateAvailable` / `claudeLatest` 判定、`IconDownload`）。

---

## 二、部署页下线，「服务管理」迁入 CLI 页

**背景**：部署页四块内容里，claude 版本管理已删、安装与更新与命令沙箱依赖在后端只有
503 占位，整页唯一还活着的是「服务管理」。页删了，它搬到「设置 → CLI」最下方，
原位置换成 IM 消息页。

### 前端
- 删除 `frontend/src/components/layout/DeploySettings.tsx`（529 行）与
  `DeploySettings.test.tsx`（256 行）。
- 新增 `frontend/src/components/layout/settings/ServiceSettings.tsx`、
  `frontend/src/store/useServiceStore.ts`、`frontend/src/transport/service.ts`
  （ccrush 与 crush 两个进程的启停/状态/日志）。
- `frontend/src/components/layout/settings/CliSettings.tsx`（+26 行）：在页尾挂上
  `ServiceSettings`。
- `frontend/src/components/layout/SettingsDrawer.tsx`：`Tab` 联合类型 `"deploy"` → `"im"`，
  导航项改为「IM消息 / Messages」（`IconChat`），懒加载目标换成 `settings/ImSettings`，
  `visited` 懒挂载集合同步。

### 文档同步
- `src/claudecode-webui/AGENTS.md`：部署约定段改写，明确「claude 版本管理已删除、
  二进制随包发布、不要把 npm 按版本下载那套机制加回来」。
- `frontend/AGENTS.md`：目录树去掉 `DeploySettings` 与 `ClaudeInstallPrompt`。
- `AccelerateSettings.tsx`、`useAppStore.ts`、`ServiceSettings.tsx`、
  `frontend/docs/pitfalls/ui-motion-settings.md` 中「设置 → 部署」的残留措辞全部清理
  （含英文 toast 里的 `Settings → Deploy`）。

---

## 三、修正微信 token 语义（`im-proto/weixin`）

**用户更正的事实**：
- `context_token` 24 小时过期，靠对方每条入站消息刷新；
- **Bearer 连接 token 永不过期**；
- **一个 claw 只能绑一个 agent，连第二个会把前一个踢掉**；
- `-14` 指该对端的 context_token 过期，不是 Bearer 失效。

### 改动
- `DefaultTokenTTL` → **`DefaultContextTTL = 24 * time.Hour`**。
- `TokenExpired(now)` **恒返回 false**（保留符号，语义改为「Bearer 不会过期」）。
- 新增 `ContextExpired(now, peer string) bool`：对端未记录或
  `now - t >= DefaultContextTTL` 时为真。
- 新增 `ContextRemaining(now, peer string) time.Duration`：未记录或已过期返回 0。
- `ErrTokenExpired` → **`ErrContextTokenExpired`**，错误文案改为
  「该对端的 context_token 已过期（24 小时内对方没发过消息），等对方再发一条消息即可恢复」。
- 辅助函数 `isTokenExpired` → `isContextTokenExpired`。
- 删除 `Poll` 里的本地 token 过期短路（Bearer 恒有效，那条分支已成死代码）。
- 文件头文档重写：Bearer 不过期、context_token 24h、`-14` 语义、10 条/24h 主动配额、
  `-2` 是配额惩罚（重试会延长惩罚，必须快速失败）、回复不占配额、
  新增「一个 claw 只能绑一个 agent」小节。
- 测试：删除旧的 token 有效期段与会挂死套件的 `TestPollSkipsWhenLocallyExpired`
  （语义变更后它会落进真实 35 秒长轮询），新增 5 个用例
  `TestBearerTokenNeverExpires` / `TestContextTokenExpiresAfter24h` /
  `TestContextTokenRefreshExtends` / `TestContextExpiredUnknownPeer` /
  `TestContextRemaining`。

---

## 四、`.security.json`：IM 渠道凭据存储

**需求**：新增一个安全文件存各 IM 渠道的 token。**用户选择 JSON 而非 YAML**——
项目是零依赖（`go.mod` 仅 `gorilla/websocket`），手写 YAML 子集解析器长期边界太多。

**为何不复用现有文件**：不放 `crushrc`（会被读进模型上下文），不放 `state.json`
（偏好与凭据混在一起）。单独一个 `.security.json`，`0600`。

### 后端 `crush-ui/security.go`（新增，~280 行）
- 数据结构 `map[string]map[string]string`（渠道 → 键值）。
- **落盘**：临时文件写入 → `Chmod(0o600)` → `Rename`，保证原子且权限不被 umask 放宽。
- **GET `/api/security`**：只回掩码（`****` + 末 4 位），另带 `path` 便于界面显示；
  **明文永不出后端**。
- **PUT `/api/security`**：三条合并规则
  1. 空字符串 → 删除该键（区分「清空某项」与「没动某项」）；
  2. 值形如 `****xxxx` 且与现有掩码一致 → 视为未修改，no-op（保证幂等）；
  3. 其余 → 覆盖。
  外来掩码（`isMasked` 前缀 `****` + 1–4 个非 `*` 尾字符）一律丢弃，不写入。
- `main.go`：`app.security` 字段 + `newSecurityStore(dataDir)` 初始化 +
  `mux.HandleFunc("/api/security", g(a.handleSecurity))`。
- `security_test.go`（新增）：8 个用例全过 —— 保存与掩码、掩码 no-op、
  外来掩码拒绝、空值清除、文件权限 0600、重新加载后仍在、空渠道丢弃、`isMasked`。

### 前端
- `frontend/src/transport/security.ts`（新增）：`ImChannelKey`
  （`feishu`|`dingtalk`|`wecom`|`qqbot`|`weixin`|`webhook`）、`fetchImSecurity`、
  `saveImSecurity`。
- `frontend/src/store/useImStore.ts`（新增）：`saved` / `path` / `drafts` /
  `touched` / `loading` / `saving` / `error`；`load`、`openChannel`（幂等，不覆盖
  半截草稿）、`setField`、`saveChannel`、`dirty`。
  **只提交 `touched` 字段**：整表提交会把掩码写回后端，或把用户没碰过的项当成清空。
  保存成功后该渠道 `touched` 清空、草稿换成新掩码。
- `frontend/src/components/layout/settings/ImSettings.tsx`（新增，~390 行）：
  六个渠道手风琴、受控输入、「已配置」绿标、保存按钮按 `dirty` 禁用、
  顶部错误条、`loading` 提示，以及「凭据存放」区显示实际路径
  （`.security.json`，0600，只存掩码）。
- 测试：`useImStore.test.ts`（8 个）+ `ImSettings.test.tsx`（6 个），共 14 个全过。

---

## 五、顺带修复

- **工作区 re-claim 改为按需协商**（`workspace_claim.go`、`rest.go`、`service_api.go`、
  `main.go`）：删除每 30 秒轮询的 `loopReclaim`（它把一次性启动动作变成永久后台写，
  日志每 30 秒刷一行、掩盖真问题）。改为「注册表真的空了才补 claim 一次」：
  - `reclaimWorkspaces` 返回值改为已认领数量；
  - `workspacePayload` 读到空列表时补 claim 并重读；
  - `handleServiceAction` 在 start 之后补一次（stop / restart 不做）。

- **`WorkspaceDialog` / `DirsSettings`**：飞牛目录授权成功后重新探测可写性，
  仍不可写则报错并中止；`addWorkspace` 成功后刷新目录列表。

---

## 验证

### 设备实测（真实返回）
| 项目 | 结果 |
|---|---|
| 安装 | 0.1.13 running，manifest 与 `appcenter-cli list` 一致 |
| GET `/api/security` 初装 | `{"channels":{},"path":"/vol3/@appshare/ccrush/config/.security.json"}` |
| PUT 两渠道 | 仅回掩码 `****_xyz` / `****7766` / `****3456`，明文不回传 |
| 磁盘权限 | `600 ccrush:ccrush`，内容为明文（设计如此） |
| 掩码原样回传 | 真值 `wx-secret-abc123456` 不变（幂等） |
| 空字符串 | 该键被删除 |
| stop → start | 配置完整保留，日志无错误 |
| UI 资源 | 新 chunk `ImSettings-BjpZtaqa.js`，入口 `index-BiE6ppJQ.js`，无部署页 chunk |
| 测试凭据 | 已清空回 `{"channels":{}}` |

### 静态检查与测试
- 前端 `tsc --noEmit`：干净。
- 前端 `vitest run`：**9 文件 / 50 用例失败，与 `git stash` 基线完全一致**
  （逐项比对确认全是既有问题，涉及 `ChatPane` / `Composer` / `Sidebar` /
  `ModelsSettings` / `SkillsSettings` 等未改动文件）。
- `crush-ui`：`go vet ./...` 静默，`go test ./...` 全过。
- `im-proto`：六个包（`dingtalk` / `feishu` / `qqbot` / `webhook` / `wecom` / `weixin`）
  `go test ./...` 全过，`go vet ./...` 静默。

---

## 未完成（下轮）

1. **IM 后端编进 ccrush，入站消息走 crush 的 session API（不走 MCP）** —— 按用户选择推迟。
   接口事实已勘明：发消息正路是 `POST /v1/workspaces/{id}/agent`（复数 `workspaces`，
   返回 202），复用 `internal/crushapi` 的类型化客户端；每个 IM 对端一个独立会话，
   key = channel + peer id 并持久化。
2. `crush-ui/rest.go` 仍硬编码 `"claude_installed": true`，前端已无消费方，可删。
3. `upgrade_callback` 升级后不重启服务（本轮走安装路径，未触发）。

---

# 0.1.14 —— IM 消息桥接入（已编译进 ccrush，真机端到端验证通过）

## 本轮新增

### 后端（crush-ui）
- 新增 `im-proto/` 作为零依赖本地模块并**内嵌进 crush-ui 仓库**（`crush-ui/im-proto/`），
  `go.mod` 用 `replace improto => ./im-proto` 引入（自包含，clone 后可构建）；六个渠道
  （feishu / dingtalk / wecom / qqbot / weixin / webhook）统一适配为
  `im_channel.go` 的 `imChannel` 接口。
- 新增 `im_session_store.go`：channel + peer → crush session id 映射，落盘
  `.im-sessions.json`（0644，不含密钥）。crush 重启会换 workspace id，所以会话
  使用前一律 `GetSession` 校验，失效即重建。
- 新增 `im_bridge.go`：入站消息 → `POST /v1/workspaces/{id}/agent`（202 异步）→
  轮询 `GetSessionMessages` + `IsBusy` → 汇总 assistant 新消息 → 回推渠道。
  每个 peer 同时只允许一轮，并发消息直接丢弃（已用并发测试锁死这个行为）。
- 新增 `im_api.go` 与 5 个路由：`GET /api/im/status`、`POST /api/im/start|stop|reload`、
  `* /api/im/hook/{channel}`。
- **安全修复（真机发现）**：回调入口最初套了鉴权 `g()`，而 IM 平台不可能带
  Bearer token，导致签名算对也全部 401。已改为免鉴权，安全由各渠道自身的
  HMAC / AES / 签名校验承担；并加了源码级回归测试防止再套回去。
- 保存凭据（`PUT /api/security`）会自动 reload + start，用户填完即可用。

### 前端（claudecode-webui/frontend）
- `ImSettings.tsx` 页首新增运行状态卡：跑没跑、各渠道能否回复、在途轮次、
  错误信息；提供启动/停止按钮。
- `transport/security.ts` 增加 `fetchImRuntime` / `controlImBridge`；
  `useImStore` 增加 runtime / toggling 与对应 action。
- 停掉后不再补读状态（补读会竞态覆盖成旧的 running 值）。

## 测试与验证
- 后端：`go test ./...` **105 项全过**，`go vet ./...` 静默。
- 前端：`useImStore` 15 项、`ImSettings` 9 项全过；`tsc --noEmit` 干净。
  全量 vitest 仍有既有失败（与本轮改动无关，已用 `git stash` 基线比对确认）。
- 真机（192.168.x.x，0.1.14 未签名包）：
  - 回调签名校验通过（HTTP 200）；
  - 入站消息 → `pending=1` + 会话建立 → agent 完成 → 回复成功投递到接收端，
    收到 `{"content":"PONG"}`；
  - 凭据保存自动启动、重启后凭据持久保留、测试痕迹已清理。

## 未完成（下轮）
1. 飞书 / 钉钉 / 企业微信三个渠道的**发送**实现目前为空（只能收不能回，
   `reply_ready=false` 已如实暴露在状态里）。
2. `upgrade_callback` 升级后不重启服务（本轮走安装路径，未触发）。
3. 同版本号重新安装不会替换二进制，必须先强制卸载（本轮已踩并已处理）。

---

## QQ bot 收消息链路修补（源码已改，未编译 / 未打包 / 未装机）

用户要求「先修补，但是不忙着编译和打包」。已改三层：

1. `im-proto/qqbot/qqbot.go`：新增 `Config.Listen(ctx, client, onMessage)`——连 WSS、
   等 op10 Hello 取心跳间隔、发 op2 Identify（token 带 `QQBot ` 前缀，intents 默认
   C2C 私信）、定时 op1 心跳（带 sequence）、收到 op0 C2C_MESSAGE_CREATE 交给回调、
   op11 ACK 保活、2 个周期无 ACK 或服务端 op7/op9 主动断线返回 error 让上层重连。
   新增导出 `CleanContent`（剥离 `<@...>` 占位符）；新增测试用 URL 注入字段
   `TokenURLOverride`/`GatewayURLOverride`（生产留空走官方地址）。
   `im-proto/go.mod` 补 `gorilla/websocket v1.5.3` 依赖 + go.sum（此前零依赖，
   加 Listen 后不再零依赖）。
2. `im_channel.go`：`qqbotChannel.ListenLoop(ctx, onIn)` 把 qqbot.Inbound 转成通用
   imInbound；token 缓存加 mutex。
3. `im_bridge.go`：`startPollers` 按类型分派 weixin.PollLoop / qqbot.ListenLoop
   到同一个「断线退避重连」壳子，不再只处理微信。

新增测试：`im-proto/qqbot/qqbot_test.go` 里 `TestListenHandshakeAndDispatch`
（本地 WSS 服务器验证握手/Identify token 前缀/忽略非 C2C 事件/私信投递/断线返回）、
`TestIntentsDefault`。

**未做（按用户要求）**：未编译、未打包、未装机。仅做了 gofmt 语法解析检查与
gorilla websocket API 签名静态核对。**下一步必须先 `go test ./...` + 顶层与
im-proto 各自编译，确认新测试真的通过，再考虑打包。**

---

## 微信 ilink 协议按 picoclaw 重写（源码已改，未编译 / 未打包 / 未装机）

用户指出凭据来自 picoclaw 且仓库有 channels 代码。在设备
`/fs/1000/ftp/picoclaw/_picoclaw_src/pkg/channels/weixin/`（api.go / types.go /
weixin.go / media.go / state.go）找到权威协议，实测确认先前 404 的根因是协议版本错。

**实测验证**：用 picoclaw 真实协议（POST /ilink/bot/getupdates + 5 个专属头 +
base_info.channel_version=2.1.1 + get_updates_buf 游标）调用户 token → HTTP 200，
返回 msgs + sync_buf + get_updates_buf；带游标二次轮询仍 200 稳定。凭据完全有效。

**im-proto/weixin/weixin.go 重写内容**：
- 路径 `/getUpdates` → `ilink/bot/getupdates`；`/sendMessage` → `ilink/bot/sendmessage`；
  用 url.Parse + path.Join 拼接（兼容用户带尾斜杠的 base_url）。
- 统一 `post()`：必带 iLink-App-Id:bot / iLink-App-ClientVersion:131329 /
  AuthorizationType:ilink_bot_token / X-WECHAT-UIN:<随机uint32 base64> / Bearer token。
- 请求体：getUpdates 用 get_updates_buf + base_info（旧的是 buf）；sendmessage 用
  msg{to_user_id, context_token, item_list[{type:1,text_item}], message_type:2,
  message_state:2} + base_info。
- Message 结构对齐 picoclaw WeixinMessage（item_list 正文、from_user_id、
  message_id int64、context_token），新增 Text() 提取文本/语音转写；保留
  From/Content/MsgID 兼容字段供适配层无改动使用。
- 错误码：ret 或 errcode 任一为 -14 即 context_token 过期（picoclaw state.go:119 同款）。
- Poll 用 get_updates_buf 推进游标，跟随服务端 longpolling_timeout_ms。
- 业务层（配额记账 SendQuota、ContextStore、TokenExpired 恒 false 语义）全部保留。

**测试源码同步**：weixin_test.go 里 TestGetUpdatesParses / TestSendTextOK /
TestPollDelivery / TestPollAutoRefreshesContextToken / TestSendTextCarriesContextToken /
TestSendWrapper 改为新协议格式；TestGetUpdatesParses 新增五个专属头断言（404 根因回归测试）。

**未做（按用户要求）**：未编译、未打包、未装机。仅做 gofmt 语法解析 + 静态符号/字段扫描。
**下一步必须先 `go test ./...`（顶层 + im-proto 各自）确认 29 项 weixin 测试真过。**

---

## 钉钉改 Stream Mode（源码已改，未编译 / 未打包 / 未装机）

用户确认 picoclaw 的 Stream Mode 是正确方式并给出凭据（实测 gettoken errcode=0 有效）。
按 picoclaw `pkg/channels/dingtalk/dingtalk.go` + 官方 SDK `dingtalk-stream-sdk-go v0.9.1`
改造：

- `im-proto/dingtalk/dingtalk.go`：Config 新增 ClientID/ClientSecret（picoclaw 的
  clientID/clientSecret，即 AppKey/AppSecret）；新增 `Config.Listen(ctx,onMessage)`——
  `client.NewStreamClient(WithAppCredential, WithAutoReconnect(true))` +
  `RegisterChatBotCallbackRouter` + `Start(ctx)`，回调从 `BotCallbackDataModel` 取
  Text.Content/SenderStaffId/ConversationId/SessionWebhook，转成 StreamInbound；
  新增 `SessionWebhookStore`（按 chatID 缓存入站带来的 session_webhook，回复要用）
  和 `Reply(ctx,webhook,text)`（`chatbot.NewChatbotReplier().SimpleReplyMarkdown`，
  title="CCrush"）。旧的 Sign/Verify/Handler/SendText（HTTP 回调 + 群机器人
  webhook）保留兼容。
- `im_channel.go`：dingtalk 凭据字段改认 clientId/clientSecret（兼容 appKey/
  appSecret）；dingtalkChannel 加 ListenLoop（回调里按 chatID 缓存 webhook）、
  Outbound 改为用 SessionWebhookStore 回复（不再返回 nil，钉钉现在能收能回）。
- `im_bridge.go`：startPollers 加 `*dingtalkChannel` 分派。
- 前端 ImSettings.tsx：钉钉字段标签改 Client ID/Client Secret（App Key/App Secret），
  去掉 robotCode 输入框，加 Stream Mode 说明。tsc --noEmit 通过。
- `im-proto/go.mod` 加 `dingtalk-stream-sdk-go v0.9.1` 依赖（SDK 运行时还需
  google/uuid、gorilla/websocket v1.5.0<已有 v1.5.3）。
- dingtalk_test.go 补 4 项 Stream Mode 测试（webhook 缓存/空值/Reply 空值/凭据字段）。

**未做（按用户要求）**：未编译、未打包、未装机。仅做语法解析 + SDK API 签名核对
（签名取自设备 picoclaw 的 module cache 中 SDK v0.9.1 源码）。
**注意**：im-proto/go.sum 与顶层 go.sum 尚无 SDK 的哈希；下次编译前必须跑
`go mod tidy`（或让 go 自动补 go.sum），否则会报 missing go.sum entry。
下一步：先 go test ./...（顶层 + im-proto），再编译打包。

---

# 0.1.15 → 0.1.17 编译打包与真机验证（本轮完成）

## 三渠道协议改造编进 ccrush，真机端到端通过

**编译/依赖**：im-proto 与顶层均 go mod tidy（GOPROXY=off，用本地缓存）。
钉钉官方 SDK `dingtalk-stream-sdk-go v0.9.1` 因 proxy.golang.org 连不上，
从设备 picoclaw module cache 拉源码，vendor 进 `im-proto/third_party/dingtalk-stream-sdk-go`
并用 go.mod replace 指向本地（自包含可移植）。依赖 pin：uuid v1.6.0 / websocket
v1.5.3 / testify v1.12.1 / go.yaml.in/yaml/v3 v3.0.6（均为本地已有版本）。

**编译暴露并修复的真实 bug**：
1. `im_bridge.go startPollers`：poll 变量签名 `func(ctx) error` 与各渠道
   `PollLoop(ctx, onIn)`/`ListenLoop(ctx, onIn)` 不匹配（一直没编译过所以没发现）。
   改为闭包绑定 `b.accept`：`poll = func(ctx) error { return c.XxxLoop(ctx, b.accept) }`。
2. `im_channel_test.go TestIMChannelReplyCapability`：旧断言「dingtalk Outbound=nil」
   与新 Stream Mode 实现冲突，改为断言非 nil，构造配置改 clientId/clientSecret。
3. **QQ token `expires_in` 有时返回字符串**（真机 `"96"`/`"7190"`，有时数字）：
   `Token.ExpiresIn int` 解码失败导致渠道反复报「无法解析响应」。改为自定义
   `flexInt` 类型实现 UnmarshalJSON 兼容字符串/数字/null，加 2 项回归测试。
4. **钉钉 SDK v0.9.1 致命 panic**（真机 ccrush 启动几十秒就 SIGSEGV 崩溃）：
   SDK 的 `StreamClient.Close()` 把 conn 置 nil，而 processLoop 内部起的读帧
   goroutine（processLoop.func6）仍对 nil conn 调 ReadMessage()，且该 goroutine
   不在 processLoop 的 defer recover 覆盖范围内 → panic 打死整个进程。
   修复：dingtalk Config.Listen 改 `WithAutoReconnect(false)`（避开内部重连置 nil），
   且**去掉 defer stream.Close()**（避免主动置 nil 触发竞态）；断线由外层 bridge
   退避重连每次新建 client。真机观察 90 秒稳定无 panic。

**测试结果**：顶层 `go test ./...` 105 项全过；im-proto 六包全过
（dingtalk 9 / qqbot 新增 2 / weixin 29 等）。前端 tsc/vite build 通过。

**打包版本**：0.1.15（首包，发现 QQ bug）→ 0.1.16（修 QQ expires_in）→
0.1.17（修钉钉 panic，最终版）。每版都：强卸（install-local，code 10237 预期）
+ install-fpk + 启动 + 哈希核对一致。

**真机验证结果（0.1.17）**：
- 四渠道全部 active（dingtalk Stream Mode / qqbot / weixin / webhook）；
- QQ 无 last_error（expires_in 修复生效）；
- 钉钉 Stream Mode 连上，进程稳定 90 秒无崩溃；
- webhook 完整闭环：入站 → pending=1 → agent 完成 → 回复投递成功，收到 `{"content":"PONG"}`。

**清理**：设备上 webhook 测试凭据已删（保留用户真实 qqbot/weixin/dingtalk 凭据），
测试脚本已删。

**未提交**：本轮所有改动（含三渠道协议改造、SDK vendor、4 项 bug 修复）尚未 commit，
按规则19等用户明确授权。前端 claudecode-webui 的 ImSettings.tsx 也未提交。

---

# 0.1.18 / 0.1.19 —— 修双投递 + context_token 持久化 + 签名打包

## 用户报告的两个问题

1. **QQ 双投递**：入站消息触发两轮 agent，用户收到两条相同回复。
2. **微信只能收不能回**：回复只出现在 ccrush 网页，发不回微信（日志报「缺少 context_token」）。

## 修复

### 1. 入站去重（修 QQ 双投递）—— `im_bridge.go`
- 新增 `seen`/`seenOrder` 去重表（窗口 2048 条，FIFO 淘汰）。
- `accept` 入口在占位**之前**按 `channel:msgID` 判重，命中直接丢弃并记日志。
- **关键细节**：`MsgID` 为空时不做去重——否则拼出 `"webhook:"` 这种常量，
  第二条无 ID 消息会被误杀（测试直接踩中，已修）。
- 根因：QQ/钉钉网关断线重连会重放消息，微信长轮询游标回退也会重复；
  没有去重就「一条消息两轮 agent、两条回复」。

### 2. context_token 持久化（修微信回不出）—— `im-proto/weixin`
- `ContextStore` 新增 `path` 字段 + `NewContextStoreAt(path)`：
  启动读回、每次 `Refresh` 原子落盘（0600，tmp+rename）。
- `buildIMChannel` 增加 `dataDir` 参数，weixin 用
  `<dataDir>/.weixin-context-tokens.json` 构造带持久化的 store
  （picoclaw 的 restoreContextTokens/persistContextTokens 同款）。
- `imSessionStore` 新增 `dataDir` 字段供上层取用。
- **加诊断日志**：`weixin 入站：peer=xxx tokenLen=N`——tokenLen=0 即服务端未下发
  context_token（这是「能收不能回」的直接证据，空值本身不报错，只能靠日志看）。

### 3. QQ 发送响应解析（误报失败）—— `im-proto/qqbot`
- `SendResult.Timestamp` 实测是 RFC3339 字符串（`"2026-12-10T02:16:12+08:00"`），
  原写成 `int64` 导致整条响应解析失败，把**已成功发送**误判成失败（真机踩过）。
- 改为 `string` + 增加 `ExtInfo`；并且**2xx 时解析失败不再报错**
  （消息已经发出去了，不该让上层以为失败而重试，那才是真造成重复投递）。

## 签名打包（用户要求）

- `SIGN=1 ./build.sh` 用 `~/.config/fnpack/certificates/` 里的开发者证书签名，
  产物 `ccrush_0.1.19_arm64_signed.fpk`，包内含 `META-INF` 签名目录。
- **实测结论**：`appcenter-cli install-fpk` 对已安装应用仍是空操作（版本停在旧版），
  签名不改变这一点。可用路径仍是：`install-local` 强卸（code 10237 预期）→
  `install-fpk` 安装。图形界面 App Center 安装签名包是否可直接升级**未验证**。

## 验证

- 测试：顶层 105 项 + im-proto 六包全过；新增去重 2 项、context_token 持久化 2 项回归测试。
- 真机 0.1.19：三渠道 active、两进程稳定、health OK。
- **去重已验证生效**：同 msgID 发两次，日志出现
  `IM webhook：重复消息（msgID 已处理过），跳过`，只驱动一轮。
- context_token 真实下发情况待用户发消息后看诊断日志确认。

---

# 0.1.20 —— 修复去重误杀微信（0.1.19 引入的回归）

## 问题
0.1.19 上了去重后，用户报「微信更坏了，ccrush 没收到入站消息」。

## 根因（日志证据）
0.1.19 日志里 `weixin 入站：peer=… tokenLen=136` 出现 4 次，但
`IM weixin 收到消息` 只有 2 次——另外 2 条被去重当成重复消息丢弃。

原因：微信的 `message_id` 实测不可靠（可能为 0 或重复）。我用
`strconv.FormatInt(MessageID, 10)` 生成 MsgID，若 message_id 为 0 或重复，
去重键就恒定相同（如 `weixin:0`），第二条起全被挡。

## 修复（双保险）
1. `im-proto/weixin` 的 `getUpdates`：`message_id == 0` 时不设 `MsgID`
   （没有可靠 id 就不参与去重，宁可重复也不要漏）。
2. `im_bridge.accept`：**微信整体不参与去重**（`dedupable := in.Channel != "weixin"`）。
   理由：微信是长轮询 + `get_updates_buf` 游标，服务端本身不重放；
   QQ/钉钉是网关长连，断线重连会重放，才真正需要去重。

## 同时确认（0.1.19 日志已证明这些是好的）
- 微信：`tokenLen=136`（context_token 拿到了）、`回复已送出（12 字）/（38 字）`
  —— context_token 持久化生效，能收能回。
- QQ：`回复已送出（306 字）/（43 字）` —— 双投递已止住。

## 诊断日志（保留）
`weixin 入站：peer=o9cq…chat tokenLen=136 msgID="…" seq=N`
—— tokenLen=0 表示服务端未下发 context_token；msgID 便于确认 id 是否可用。

## 测试与装机
- 顶层 108 项全过（新增 `TestIMBridgeWeixinNotDeduped` 回归）；
  im-proto 六包全过。
- 签名打包 `ccrush_0.1.20_arm64_signed.fpk`（sha256 f40fd64b…），
  已装机：哈希一致、两进程、health OK、三渠道 active。

---

# 0.1.21 —— 升级钉钉 SDK 根治进程崩溃

## 问题
用户报「进程昨晚崩了」。日志栈：
```
panic: send on closed channel
goroutine ... processLoop.func6()
  dingtalk-stream-sdk-go@v0.9.1/client/client.go:161
```
时间是启动后约 50 分钟（断线触发）。

## 根因
钉钉 SDK **v0.9.1 的 processLoop 有并发 bug**（第二次崩溃）：
- `defer close(closeChan)` 与读帧 goroutine 的 `closeChan <- struct{}{}` 冲突
  → `send on closed channel`，panic 打死整个 ccrush 进程。
- 之前 0.1.17 修的是另一个（nil-conn SIGSEGV），同一个 goroutine 的两个竞态。
- SDK 的 recover 只保护 processLoop 本体，保护不到它内部起的读帧 goroutine。

## 修复：升级到 v0.9.2-beta.1
从 GitHub 拉源码 vendor 进 `im-proto/third_party/dingtalk-stream-sdk-go`（替换 v0.9.1），
go.mod（im-proto + 顶层）版本改 v0.9.2-beta.1。
**源码层面确认 v0.9.2 修了两处**：
- 注释明写 `Use context instead of closeChan to avoid send-on-closed-channel panic`；
- 读帧 goroutine 加了 `defer recover()`，任何 panic 都不会再打死进程；
- `Close()` 用 lifecycleCtx cancel 让读 goroutine 优雅退出。
API 完全兼容（NewStreamClient/Start/RegisterChatBotCallbackRouter 等签名不变）。
恢复 `WithAutoReconnect(true)` + `defer stream.Close()`（v0.9.2 下安全，避免连接泄漏）。

## 验证
- 顶层 108 项测试 + im-proto 六包全过。
- 签名包 `ccrush_0.1.21_arm64_signed.fpk`（sha256 feef607d…），已装机：
  哈希一致、两进程、health OK、三渠道 active。
- **长时稳定性无法在本地短时间复现**（崩溃在启动后 ~50 分钟断线才触发），
  需实际运行观察；但从 SDK 源码已确认两个 panic 点都被修复 + 加了兜底 recover。

---

# 0.1.22 —— 按官方 openclaw-weixin 对齐微信发送参数 + 新图标

用户报「微信还是发不出来，参考 @tencent-weixin/openclaw-weixin」。
下载 npm 包 `@tencent-weixin/openclaw-weixin@2.4.10` 解压读源码，对比发现我的
发送参数与官方实现有三处关键差异（HTTP 都是 200 但消息不投递到微信客户端）：

1. **缺 `client_id` 与 `from_user_id: ""`**（openclaw buildTextMessageReq 必带）
2. **`iLink-App-ClientVersion` 用错了版本**：picoclaw 是 131329（2.1.1），
   openclaw v2.4.10 是 `(2<<16)|(4<<8)|10 = 131594`
3. **`base_info.channel_version` 用 2.1.1**，openclaw 用 `2.4.10`；
   且 openclaw 所有请求都带 `bot_agent`（默认 "OpenClaw"）

修改 `im-proto/weixin/weixin.go`：
- 常量改为 iLinkClientVersion=131594 / channelVersion="2.4.10" / botAgent="CCrush"；
- getUpdates 与 sendMessage 的 base_info 都带 bot_agent；
- SendText 的 msg 补 `from_user_id:""` 和唯一 `client_id`
  （`ccrush:<毫秒>-<8hex>`，格式同 openclaw generateId）；
- 新增 newClientID()（crypto/rand + time.Now().UnixMilli()）。

对照实验：用真 token 分别以旧参数（2.1.1/无 client_id）和新参数（2.4.10/有
client_id/bot_agent）直接调 sendmessage，**两者都返回 HTTP 200 + message_id**
——API 层面无法区分是否真投递，只能靠用户实机确认。

另：用户已把新图标放进 template（ICON.PNG / ICON_256.PNG / images/icon_64.png /
icon_256.png，08:46 更新），build.sh 自动打包，真机 icon_64.png md5 已核对一致。

签名包 `ccrush_0.1.22_arm64_signed.fpk`（sha256 478c70f5…）已装机：哈希一致、
两进程、health OK、三渠道 active、新图标生效。108 项测试全过。

---

# 0.1.23 —— IM 消息到达早于 workspace 挂载时主动 reclaim

## 问题
用户报「入站和出站都不通」，IM 面板报错：
`取工作区失败：crush server 里还没有 workspace：请在有项目的目录里跑一次 crush TUI`

## 根因
crush 重启后 workspace registry 是空的；re-claim（把授权目录认回来）只在
访问 web 工作区页（rest.go:223）或启动服务（service_api.go:230）时触发。
IM 消息若先于这两者到达，`startTurn` 里 `b.app.workspace()` 直接失败 →
消息被丢弃。日志证据：`09:08:36 weixin 入站` 之后只有 `09:08:39 re-claim 完成`，
中间没有「收到消息」。

## 修复（`im_bridge.go` startTurn）
取 workspace 失败时，主动调用 `b.app.reclaimWorkspaces(ctx)` 认回授权目录，
再取一次 workspace；仍失败才 abandon。这样 IM 消息不再依赖用户先访问 web。

## 验证
- 顶层 108 项测试全过；签名包 `ccrush_0.1.23_arm64_signed.fpk`
  （sha256 a444cc41…）已装机：两进程、health OK、四渠道无错误。
- 模拟 crush 重启后（不访问 web）直接发 IM 消息：错误从「取工作区失败」
  变成「发送给 crush 失败：agent coordinator not initialized」——证明 self-reclaim
  已生效（workspace 拿到了）；后者是用 `kill -9` 强杀 crush 造成的异常态
  （coordinator 没初始化），不属于正常路径。完整重启 appcenter 后恢复。

## 备注
用户当前反馈的「微信入站/出站都不通」需重新确认：0.1.23 出厂状态下
四渠道 active、无错误、IM 桥 webhook 闭环正常（hook 200 → pending → agent → 发送）。

---

## 排查「服务被杀死、端口被占用」+ 对比 130.7 的 ClaudeCode/opencode 服务管理

用户要求连 130.7 看 ClaudeCode/opencode 怎么管理后台 server。

### 130.7 两个应用的管理模式
- **ClaudeCode**：单进程 + pidfile。`cmd/main` 的 start 先 status（幂等），
  stop 优雅 TERM→等 10s→KILL；状态只看 pidfile。
- **opencode**：shell 只是胶水，所有状态逻辑收进 Go gateway 二进制
  （`gateway_arm64/amd64 start|stop|status`），status 由二进制自己判断，
  更不容易因环境变量缺失误判。

### 对照：我的 ccrush 服务管理其实已覆盖且更强
`template/cmd/common` 已有：
- `spawn_detached` 用 `setsid bash -c 'exec ...'` 保证 `$!` 是真 PID
  （注释明确记着「setsid 在非组长时会 fork 一次，$! 拿到父进程 PID」的坑）；
- `pid_is_ours` 校验 `/proc/PID/cmdline` 防止 PID 复用误判；
- `pid_by_port` 用 ss / /proc/net/tcp 反查端口占用者，绝不靠命令行字符串匹配；
- `get_status` 要求两个进程都活才返回 0。
`cmd/main` 的 start/stop/restart/reload/crush-start/crush-stop 都先清端口孤儿。

### 本次「端口被占用」的真相
是我前几轮排查 self-reclaim 时用 `pkill -f 'crush server --host'` + 手动
`sudo -u ccrush nohup ...` 重启 crush，**绕过了 appcenter 的 pidfile**，
留下孤儿 crush 进程占着 18089，而 pidfile 里是旧 PID → appcenter watcher
反复判定「PID xxx 不是本应用进程」并尝试重启 → 端口被占。
**不是产品 bug，是测试操作制造的混乱。**

另外：直接手动跑 `cmd/main status` 会因没传 `TRIM_PKGVAR` 环境变量而误判
（PID_DIR=/pid 不存在）；appcenter-cli 调用时会注入正确环境变量，实测
`sudo env TRIM_APPDEST=... TRIM_PKGVAR=... cmd/main status` 退出码 0、
appcenter list 显示 running。

### 处理
用 appcenter stop + pkill 残留 + 清 pidfile + appcenter start 完整重启一次，
现在：2 进程、2 端口、status=0、health OK、IM 三渠道无错误、20 秒观察无反复重启。

### 可借鉴但未做的改进
opencode 把 status 收进二进制的做法更抗环境变量缺失。我的脚本在
appcenter 正常调用下正确，暂不为「手动裸跑 cmd/main」这种非标准场景改架构。

---

# 0.1.24 —— 安装/卸载向导变量 + 双架构 fpk（上架准备）

用户要求：配置安装向导变量与卸载向导变量（卸载参考 opencode/ClaudeCode 但保留资源目录内容），交叉编译 x86 与 arm 打两个 fpk 供手动安装，没问题就上架飞牛应用中心。

## 向导变量

**安装向导**（`template/wizard/install`）：
- `wizard_web_port`（text，默认 18090，1-65535 校验）
- `wizard_crush_port`（text，默认 18089，内部端口）
- `wizard_initial_password`（password，必填，至少 6 位）
- install_callback/init 读取这些变量，**缺失时用默认值兜底**（保留 fnos-cli 命令行安装能力，回应最初的约束）。两端口相同时自动错开。

**卸载向导**（`template/wizard/uninstall`）：
- `wizard_data_action`（radio）：keep（默认，保留全部）/ keep_workspace（删配置与会话但**完整保留 workspace 资源目录**）/ delete（全删）
- uninstall_callback 加**升级守卫**（TRIM_APP_STATUS=UPGRADE 时不清理）；未传变量的卸载一律按 keep，绝不误删；删除时也只删 ccrush 自己的共享子目录，不碰 @appshare 下其它应用。参考 opencode/ClaudeCode 的变量读取方式。

## 双架构打包

- build.sh 加第二个参数 TARGET_ARCH（arm64 默认 / amd64）：决定 GOARCH 交叉编译、上游 crush 二进制路径、manifest.platform（arm/x86）、产物文件名（arm64/x86_64）。
- 架构校验改用**包内 crush 二进制自身的架构**（`file -b`）——fnpack 不会把自定义根文件 expected-arch 打进包（实测踩坑）。
- amd64 crush 取自上游 `crush_0.104.0_Linux_x86_64.tar.gz`（校验和匹配）。

## 产物（已自检）
- `ccrush_0.1.24_arm64_signed.fpk` sha256 3571e29c…（platform=arm，两二进制 aarch64）
- `ccrush_0.1.24_x86_64_signed.fpk` sha256 7156701e…（platform=x86，两二进制 x86-64）
- 两者均含：安装向导 3 变量、卸载向导 1 变量、install/uninstall callback 读取逻辑、新图标（icon_64 md5 34f5e4ce…）。

**未做**：未装机验证新向导（等用户手动安装 x86/arm 后确认）；未上架应用中心。

---

## AskUserQuestion：Web 端就地作答（替代“请到 TUI 处理”）

用户报功能缺陷：crush 提问时 Web 端只显示「当前 Web 端暂不支持回答，请到 TUI 处理」，agent 一直挂着。

【根因】hub.go 的 EventQuestionRequest 是 MVP 跳过逻辑；但前端其实早有 AskUserQuestionPanel——那是 claude CLI 的 can_use_tool 通道，协议不同（updatedInput），不能直接用。crush 自己有独立 API：POST /v1/workspaces/{id}/questions/answer + questions/cancel，事件是 question_batch_request。同上游 crush-web 的 internal/web/approval.go 已有完整实现可作参考。

【后端 crush-ui】
- hub.go：EventQuestionRequest 解析完整 crushapi.QuestionRequest，存 sessState.question、markBusy、emit("question")；EventQuestionNotification emit("question.resolved") 并 resyncState。
- WS 命令 question_answer / question_cancel：从 rawCmd 解析 batch_request_id + responses，校验是当前待答批次，调 crush.AnswerQuestions/CancelQuestions，成功后 emit question.resolved。dispatch 增加 rawCmd 参数。
- crushapi types 已有 QuestionRequest/Item/Choice/Answer/Response，无需新增。

【前端 claudecode-webui/frontend】
- transport/types.ts：新增 WireEvent kind "question"/"question.resolved"、CrushQuestionRequest/Item/Response 类型、ClientCommand question_answer/question_cancel。
- useAppStore：新增 questions: Record<sid, CrushQuestionRequest[]>，处理两类事件；新增 replyQuestion action（发 WS 命令，等 question.resolved 确认帧再撤卡）。
- 新组件 src/components/permission/QuestionPanel.tsx：按题型 yes_no / single_choice / multi_choice / free_text 渲染，逐题收集，提交前完整性校验，支持取消。与已有的 AskUserQuestionPanel（claude 协议）明确分离、不混用。
- ChatPane：在审批浮层里渲染 crush 问题卡片。
- 新增 QuestionPanel.test.tsx 3 项测试（提交结构/未答校验/取消）全过。

【验证】后端 108 项测试全过、go vet 静默；前端 tsc 通过、QuestionPanel 3 项测试全过。

---

## 四项修复：AskUserQuestion / 品牌 / logo / 设置抽屉（源码完成，未打包）

用户要求「测试改 x86 修一下：1) AskUserQuestion 当前 Web 端不支持回答的缺陷；2) 残留 Claude 品牌、修正关于；3) logo 换 src/crush-web Pantera 主题字色 logo；4) 设置抽屉通用/CLI/加速/访问页面能修就修、修不了删代码」。全部完成：

1) **AskUserQuestion Web 端就地作答**（详见前面同名小节）：后端 hub 转发 question_batch_request + 新增 WS 命令 question_answer/cancel 走 crush API；前端新 QuestionPanel（yes_no/单选/多选/文本）+ store questions 状态 + replyQuestion。替代「请到 TUI 处理」。
2) **品牌/关于**：AboutSettings 文案改 Crush、GitHub 链接改 redbrotherchen/ccrush；顺带清理 document.title、AuthCallback、sessionExport 默认标题、Sidebar 品牌测试的 Claude 残留（协议标识符/模型名保留）。
3) **logo**：Icons.tsx 的 BrandMark 换成 crush-web sidebar.html 的 "crush" 像素 path + 渐变 #ff60ff→#6b50ff（Pantera），size 为高度按比例算宽，清掉 claudeCodeMark。
4) **设置抽屉**：确认后端无 /api/settings/proxy、TCP 访问配置、/api/sandbox/config（/api/sandbox 是 503 stub）→ 删除「加速」「访问」两个 tab 及孤立组件/测试；CLI 页删掉点了报错的命令沙箱开关（保留权限模式/服务管理）；App.tsx settingsTab 类型同步。

验证：tsc 通过；关键测试 QuestionPanel 3/3 + AboutSettings 3/3 + SettingsDrawer 6/6 + CliSettings 24/24 + sessionExport 2/2；后端 108 项全过；前端已 build 并同步 dist（entry index-DQAmbhUY.js）。**按用户此前「暂时先不打包」的节奏，本轮未打包**，等确认后再打 arm64/x86 双包。

---

## 排查：工作区内文件读写仍弹审批卡

用户问「当前工作区目录读写为什么频繁弹审批卡」。审计 hub.go shouldAutoApprove 逻辑并加固（源码完成，未打包）：

【原逻辑】仅当工具 ∈ {write, edit, multiedit}、Danger 为空、req.Path 落在 workspace 内才 auto approve（allow_session）。三个条件任一不满足就弹卡。

【加固】
1. 白名单扩展：加 apply_patch / patch / create / write_file / notebook_edit（crush 不同版本文件工具命名不同）。命令类（bash/shell/execute）仍不放行——这是有意设计。
2. **Params 兜底**：crush 有些版本把路径只放 Params（顶层 path 为空），原先直接不放行；现在 req.Path 为空时用 pathFromParams() 从 path/file_path/filepath/filename/file/target/notebook_path 里抠。
3. **诊断日志**：shouldAutoApprove 每个判断分支都 log（工具名/path/ws/inDir/danger），下次真机触发可直接看到是哪一条没过。

【待确认】若审批卡是 bash/命令执行类，弹卡是**设计如此**（工作区内跑任意命令不能自动放行）；诊断日志会显示工具名。等用户实测反馈日志定位。

测试：新增 autoapprove_test.go（pathFromParams/白名单/insideDir/JSON shape）全过；全量 go test 通过。

---

## 审批卡根因确认：agent 用 cat 读工作区文件（bash 工具）

用户确认弹卡的工具是 `cat`——crush agent 读文件走 bash 命令而非专门的 read 工具，
原 autoApprove 白名单只有文件写入工具（write/edit/...），命令类一律弹卡，
所以「工作区目录读写」每次都卡。

【修复（源码，未打包）】shouldAutoApprove 增加 bash 只读分支：
- bashTools={bash,shell,execute,exec,terminal}；
- commandFromParams 从 params.command/cmd/script/input 抠命令串；
- isReadOnlyWorkspaceCommand 严格判定：①无 shell 元字符（;|&$><`引号反斜杠括号
  通配符等）；②首词在只读命令白名单 cat/head/tail/less/more/wc/stat/file/ls/pwd/
  find/sed/grep/rg/echo/printf；③每个非选项参数都在 workspace 内；④选项必须是
  简单 -abc 形式；⑤Danger 非空仍不放行。拿不准一律弹卡。
- 诊断日志保留（放行/拦截都打原因）。

【安全性】命令执行类仍默认弹卡，只放行工作区内的纯只读命令；
rm/重定向/管道/命令替换/越界路径全部拒绝（有单测覆盖）。

测试：autoapprove_test.go 新增 TestReadOnlyWorkspaceCommand（6 放行 / 9 拒绝）
+ TestCommandFromParams 全过；全量 go test 通过。

---

## 删除 CLI 页坏功能 + 免批前缀（源码完成）

用户要求删除坏代码块：标准/极简模式（claude --bare，crush 不支持）、命令沙箱、常驻会话数、空闲回收、并发子代理数、子代理递归深度（默认不允许再代理）、免批命令前缀（.crushrc permissions allow 已配好）。

【核实】后端 /api/settings 只处理 providers/selected/permission_mode；GET 里 sandbox_enabled/idle_minutes/max_sessions 是硬编码默认值；PUT 忽略 subagent_max_concurrent/subagent_spawn_depth/bash_prefixes。全是坏功能。

【删除】
- CliSettings.tsx 重写：只保留「默认权限」（走 setPermissionMode→crush SetPermissionsSkip，真实可用）+ ServiceSettings（服务管理）。
- WorkspacePicker.tsx 删「标准/极简模式」胶囊选择器（工作区胶囊保留，Props 不变）。
- 删文件：BashPrefixDialog.tsx/.test.tsx、lib/bashPrefix.ts/.test.ts。
- transport/types.ts 的 PublicSettings/SettingsPatch 删 sandbox_enabled/idle_minutes/max_sessions/subagent_max_concurrent/subagent_spawn_depth/bash_prefixes；providerForm 默认值同步；useAppStore 对应清理。
- ChatPane/Composer/CliSettings 改基于 sandbox.available 判断沙箱档位可用性（不再读坏字段）。
- 重写 CliSettings.test.tsx（只测权限档位+服务管理，确认坏项不存在）。
- 顺手修 bug：CliSettings.changeDefaultMode 对非危险档位不再误弹确认（permissionModeWarning 返回对象，旧 if(warn) 恒真）。

【保留】Composer 输入框下的权限模式下拉（permission_mode，默认模式/完全权限）——可用，未删。store 内 newChatMode/sessionMode 死代码保留（用户已点不到选择器，删之牵连 newChat 流程太深）。

【验证】tsc 0 error；WorkspacePicker/CliSettings/QuestionPanel/AboutSettings/SettingsDrawer 共 22 项测试通过。未打包。

---

## 进程归属调整：引擎交给 ccrush，shell 只留自举

按「引擎可以由 ccrush 托管，但 restart 必须留在外面」的判断重构了进程管理。

【为什么】`cmd/main` 那 230 行大半在绕「shell 没有进程模型」：`$!` 拿到之后要
校验 PID 是不是自己的（PID 会被复用）、进程死了收不到通知、`setsid` 要为
`exec` 包一层防 `$!` 失效、端口占用要扫 `/proc/net/tcp` 反查 inode。更关键的
是引擎崩溃恢复后必须重新 claim 授权目录，而清单在 `state.json` 里，shell 只能
sed 去猜（早先「升级后授权目录消失」正是这么来的）。

【Go 侧新增 `engine.go`】
- `engineManager`：`exec.Cmd` + `Setpgid` 拉起引擎、`Wait` 收尸、TERM→5s→KILL 停止。
- 崩溃重启带退避：1s→2s→5s→10s→30s→60s 封顶；稳定跑过 10 分钟的实例崩了重置计数。
- `watchdog` 每 15s 兜底探测（连续两次失败且手上无子进程才重启），认得住「ccrush 被 SIGKILL 留下的孤儿」。
- 孤儿识别靠环境标记 `CCRUSH_MANAGED_ENGINE`，不靠路径也不靠端口：同目录的
  crush 很可能是 systemd 或手工起的，那不是我们的进程。启动时若发现带标记的
  孤儿，**接管**而不是杀掉重建（引擎不重启，会话与工作区不丢）。
- 停止前 `SIGTERM` 后轮询 `kill -0`，比等 `Wait` 更直接；退出时先停引擎再关 HTTP。
- 新增 `-crush-bin` / `-crush-data-dir` 两个 flag；打包形态下由 `cmd/common`
  显式传入，不依赖 XDG 默认值（那在用户 home）。

【`service_api.go`】
- `serviceAction` 只剩 `restart`（走 `cmd/main`），`start`/`stop`/`reload` 改为
  本进程内直接调 `engineManager`，错误从「shell 合并输出」变成具体 error。
- `serviceStatus` 拆出 `engine_managed` / `engine_owned` / `restartable` 三位；
  旧 `managed` 保留为「至少有一个动作能做」。
- 修掉一个真 bug：端口探测写死 `127.0.0.1`，而服务绑在具体网卡上时 loopback
  没有监听，状态页长期误报「未运行」。现在改成跟着 `-bind` / `-crush-url` 的
  实际主机走，通配地址（0.0.0.0/::）翻成回环。

【shell 侧】
- `cmd/common`：服务表只剩 ccrush 一行；`get_status` 只按 ccrush 判活（与
  manifest 的 `service_port=18090`、`checkport=true` 对齐）。早先要求「两个进程
  都活」，引擎一崩应用中心就认为整个应用挂了。
- `cmd/main`：删掉 `crush-start` / `crush-stop` / `reload` 三个分支，只留
  `start|stop|restart|status`。`start_services` 去掉 `only` 参数（没有第二个服务可挑）。
- `selftest.sh`：第 13 项改为「kill -9 引擎后看护应把它拉回来」。

【前端】
- `ServiceStatus` 加三位；`ServiceSettingsPage` 三类按钮分别判可用性
  （启动/重载看 `engine_managed`，停止还要 `engine_owned`，重启看 `restartable`）。
  引擎由外部托管时保留重载、禁用停止并解释原因。
- 非托管提示里的命令从 `crush-server.service` 改成 `ccrush.service`。

【验证】
- 隔离环境实测：引擎 0.4s 就绪、`kill -9` 后 3s 内由看护拉起（换新 pid）、
  TERM ccrush 时引擎 200ms 内一起退出、KILL -9 ccrush 后孤儿被新实例接管且仍可停止。
- `go build ./... && go vet ./... && go test ./...` 全绿；新增 `engine_test.go`
  7 例（退避单调、只认同目录二进制、环境标记识别、探测地址换算等）。
- 前端 `tsc --noEmit` 干净；`ServiceSettingsPage.test.tsx` 7 例全过。

未打包（按要求）。

## 首次安装的工作区：删掉安装期的临时 claim

**问题**：`cmd/install_callback` 在安装阶段临时拉起一个 crush、`POST /v1/workspaces`
claim 一次、再把它杀掉，指望这样"装完第一次打开界面就有工作区"。

**根因**：crush 的 workspace 注册表**不持久化**。实测：claim 返回 200、目标目录下
确实生成了 `.crush/`（crush.db / crush.lock / .gitignore），随后 kill 掉 crush、用
同一个 `--data-dir` 重启，`GET /v1/workspaces` 又是 `[]`。所以"claim 完就杀掉"
等于什么都没做——用户装完第一次打开，界面照样空白。

**修法**：安装期只保证目录存在，把挂载交给真正会一直活着的那个进程。

- `cmd/install_callback`：删掉整段 `claim_first_workspace()`（约 60 行，含临时
  `nohup crush server`、`wait_health` 轮询、`curl` claim、自己起的才杀的清理逻辑）
  及对它的调用，原位留一段说明为什么不能这么做。收尾日志改为「默认工作区目录：
  …（服务启动后自动挂载）」。
- 这条链路本来就已经通了，只是被安装期的假动作遮住：服务表（`cmd/common`）用
  `-workspace ${SHARE_WS}` 把默认目录传给 ccrush，`workspace_claim.go` 的
  `authorizedDirs()` 把它排在清单首位，引擎就绪后 `reclaimWorkspaces()` 就 claim 它。
  引擎崩溃被看护拉起来时同一条路径会再走一遍。
- 顺带守住"业务状态归 Go"：安装脚本不再拼 JSON 去写 `state.json` 的
  `authorized_dirs`。早先"升级后授权目录消失"就是 shell 猜 JSON 造成的。
- `crush-ui/main.go` 启动注释同步（工作区现在只有两步：ccrush 自己管、cmd/main 不管；
  安装脚本也不再 claim）。
- `selftest.sh` 第 5 项改为**轮询**引擎健康：引擎本来就是异步启动的（这样面板在
  引擎慢启动期间也能打开），立即断言必然偶发失败。第 6 项注释改成"首次启动自动
  挂载工作区"。
- `README.md`：检查项数目 24→25；补一段说明安装脚本为何不 claim；"进程归属"一节
  补首次安装工作区由谁负责。

**验证**（本机模拟 install → start → stop 全链路）：

- `KEEP=1 ./build.sh` + `./selftest.sh`：**25 项全过**。第 6 项实测 5s 后工作区
  出现且路径正是共享目录；第 13 项 `kill -9` 引擎后 6s 由看护拉起。
- `go build ./... && go vet ./... && go test ./...` 全绿。

## 移除面板「重启」按钮：它结构上不可能成功

**问题**：设置 → 服务里有个「重启」按钮，点了服务就死，端口全空，必须去应用
中心手点启动。

**根因**：`service_api.go` 用 `exec.CommandContext(r.Context(), script, "restart")`
跑重启脚本。而 restart 的第一步就是停掉 ccrush 自己——HTTP 连接随即断开，
Go 的 `Request.Context()` 被取消，`exec.CommandContext` 立刻对这个子 shell 发
SIGKILL，后面的启动步骤永远跑不到。实测日志只有两行：

```
16:59:51 停止 ccrush (PID 2848303)
16:59:51 停止 crush 引擎 pid=2848322
```

之后再无任何「启动 ccrush」，`curl` 返回 000 / rc 52，端口 18089/18090 全空。
对照组手动执行 `bash cmd/main restart` 完全正常（`重启完成`，两个端口都 200），
所以脚本没问题，是「用请求 ctx 托着会杀掉自己的子进程」这件事本身没救。

**修法**：不是修 bug，是把这个动作删干净——应用中心本来就没有 restart
（fnOS 生命周期契约只有 `start|stop|status`，`ctl_stop=true` 只表示面板上有
启动/停止/状态），面板也不该假装能做到。

- 前端：`ServiceAction` 去掉 `"restart"`；`ServiceStatus.restartable` 字段删除；
  `ServiceSettingsPage` 删掉重启按钮与相应注释，可用性判断从三个能力位收敛
  成两个（`engine_managed` 决定能不能点，`engine_owned` 决定能不能停），
  并在文案里指向应用中心 / `systemctl --user restart ccrush.service`。
- 后端：删 `serviceAction` 白名单、`scriptMain()`、`runMain()`、`Restartable`
  字段与判定。`handleServiceAction` 现在只把三个引擎动作转给
  `handleEngineAction`；`/api/service/restart` 明确返回 409 并解释原因
  （老前端不会静默 404）。
- shell：`cmd/main` 保留 `restart` 分支（手动排障、升级脚本还能用），注释
  写清「面板不会用它，因为那条路上必然自杀」；`cmd/common` 删掉
  `SELF_SCRIPT` / `CCRUSH_MAIN_SCRIPT` 注入——它唯一消费者就是被删掉的
  `scriptMain()`。
- 测试：`ServiceSettingsPage.test.tsx` 改成断言**不存在**重启按钮，
  并把「引擎不可托管」的用例从「重启也禁」收敛为「重载/停止都禁」。

**顺带修掉「升级完停在 stopped」**：`cmd/upgrade_callback` 里 `upgrade_init`
停完服务就 `exit 0`，升级后没人再把服务拉起来，必须去应用中心手点。现在照
`config_callback` 的样子补了 `if ! get_status; then start_services; fi`
（`start` 内部先判活，天然幂等）。移除重启按钮之后这条更重要——用户已经没有
「点一下就活」的入口了。

## 数据目录设置不生效：两层原因，其中一层是上游只认全局层

**现象**：在「设置 → CLI → 配置写入」里改 `options.data_directory`，返回 200、
磁盘也真写了，但界面上回读还是老值，重启也不变。

**根因一（上游）**：`options.data_directory` **只认全局层**。隔离环境实测
（独立 HOME + 独立 `--data-dir`）：

| 写入 | 磁盘 | `GET /v1/workspaces/{id}/config` 回读 | 重启后实际 data_dir |
|---|---|---|---|
| scope 1（工作区） | 写了 `ws/.crush/crush.json` | 仍是 `ws/.crush` | 仍是 `ws/.crush`（不生效） |
| scope 0（全局） | 写了 `~/.local/share/crush/crush.json` | 仍是 `ws/.crush`（回读假） | **新目录（生效，目录也真建了）** |

**根因二（我们这边）**：`runtime.go` 的 `configValues()` 不管 scope 都读
`GET /v1/workspaces/{id}/config`，而这个端点返回的是**生效值**，不是写入值。
所以「保存成功但没变」在界面上看起来像是我们丢了写入。加上面板默认 scope 是
1（`AdvancedConfig.tsx` 的 `useState<Scope>(1)`），用户从界面改这个键**必然**
落空。

**修法**（不做无用功，只把真相摆到用户面前）：

- 后端 PUT：`scope=1` 且 `key=options.data_directory` 直接返回 400，文案说明
  「只对全局生效」「保存后要在服务里重载引擎」「工作区级写入会被静默忽略」。
  不再写盘，也不让上游那个假 200 传出去。
- 前端：这个键在「当前工作区」档下禁用保存/清除，行内给出黄色提示让用户切到
  「全局」；说明文字补上「只对全局生效、改完要重载引擎」。
- `configValues()` 加注释说明它返回的是生效值，避免下次有人以为能回读写入值。

## QQbot 凭据没有硬编码，是状态显示一直在报陈旧的错

**排查结论**：`im-proto` 里**没有任何**硬编码的 AppID / AppSecret / 路径。
全仓 grep `/home/`、`/vol`、`1906020948` 零命中，只有正常的官方 URL 常量
（`api.sgroup.qq.com`、`bots.qq.com/app/getAppAccessToken` 等）。凭据本身有效：
直接 `POST https://bots.qq.com/app/getAppAccessToken` 能拿到 `access_token`；
用 Go 侧 `qqbot.Config.FetchToken` 读同一份 `.security.json` 也成功。

**真正的问题**：`/api/im/status` 一直显示
`连接失败：qqbot token: 空 token，响应 {"code":100016,...invalid appid or secret}`，
但 `ss -tnp` 实测该进程有 4 条到 :443 的 ESTAB 长连接、十几秒不掉，
`journalctl` 里也只有「IM qqbot 开始长连接收」，没有任何「连接失败」。那条
100016 是很早（appSecret 还没填好时）留下的。

**根因**：`clearErr()` 只在 `deliverReply` 发送成功后调用，**长连接成功不清错**；
`Describe()` 又把 `lastErr[name]` 原样输出；`active` 还是硬编码的 `true`。
三件事叠起来 = 一条早已不成立的错误被无限期展示，看起来像「一直在失败」。

**修法**：

- 把「发送错误」和「连接错误」拆成两个 map。它们的生命周期不同：发送错了
  要等下次发送成功才该消失；连接错了一次、重连成功就不成立。混在一起，要么
  连接断了以后永远挂着旧错，要么一次重连把刚发生的发送失败抹掉。
- `startPollers` 的循环里，**每次 poll 之前**先 `clearConnErr`。poll 只在断线
  时返回，所以「重连之后一直不返回」就等于「这次连上了」。
- `reloadLocked()` 重建渠道时把两组错误都清掉：凭据改了、渠道重建了，再展示
  旧错误只会让人以为新配置也不对。
- 新增 `lastConnErr` / `recordConnErr` / `clearConnErr`；`Describe()` 优先展示
  连接错误，没有才回落到发送错误。`active` 的语义在注释里说明清楚：它表示
  「渠道构造出来了」（凭据齐全），不是「长连接活着」。

**验证**：`go test` 新增 3 例——工作区级 data_directory 被拒且没发到上游、
连接错误优先于发送错误且清连接错不会连带抹掉发送错、`Reload()` 后两组错误
都作废。

## selftest 第 4 项的竞态

第 4 项「进程与 PID 文件」在 `main start` 返回后立即断言 `crush.pid` 存在。
但引擎是**异步**拉起的（这是刻意设计：`main start` 不等引擎，面板才能在引擎慢
启动期间打开），所以引擎的 pid 文件可能晚几百毫秒才写。实测 25 项里偶发 1 项
失败。改成和第 5 项一样轮询等文件出现（最多 10s）。重跑 25 项全过。

## 0.1.27：打包清理、卸载向导与 manifest 描述

四条打包侧的收尾，都不涉及功能逻辑，但每一条都会直接影响用户装包后的观感。

### `.bak` 文件混进包里

`template/cmd/` 与 `template/wizard/` 下留着 2026-12-09 手改脚本时产生的
`*.bak-20261209-*` 备份（共 5 个）。`build.sh` 用 `cp "$TPL"/cmd/*` 这类通配符
拷骨架，备份文件被原样打进包——装到设备上只是没人会读的脏文件，真出问题时还
容易被人误当成脚本执行。

两处都改：删掉现有备份；`build.sh` 的拷目录动作换成 `tar --exclude`（`tar` 一定
有，`rsync` 不保证每台机器装了），并在「解包核对」段加硬检查，包内出现
`*.bak` / `*.bak-*` / `*~` / `*.orig` 就以非 0 退出。两道防线：删一次治当下，
检查治复发。

### 卸载向导从三项收敛为两项

原来的 `keep` / `keep_workspace` / `delete` 三个选项里，`delete` 会
`rm -rf "${S_WS}"`，也就是把 `@appshare/ccrush/workspace` 里的项目文件一起删掉。
用户明确不需要这个行为，飞牛上其它应用的做法也是「卸载只管自己的运行数据，
用户在文件管理里看得见的资源目录不碰」。

现在只有「保留用户数据」（`keep`，默认）和「删除用户数据」（`delete`）两项，
两种都不动资源目录。`uninstall_callback` 相应重写：

- 先停服务、清 PID 与 `service.conf` / `workspace-id`（两项都做，这些不是用户数据）；
- `delete` 只清 `TRIM_PKGVAR` 里的 `logs/` 与 `pid/`，以及 `TRIM_PKGTMP` 里的内容；
- `TRIM_PKGVAR` / `TRIM_PKGTMP` / `TRIM_PKGHOME` / `TRIM_PKGMETA` 目录本身由框架
  创建、迁移和回收，脚本不 `rm -rf` 整个目录，只清自己在里面放的东西；
- 空变量防护：框架在命令行卸载时这些变量可能为空，`rm -rf "${VAR}"` 空值会变成
  对根目录动手。所有删除都先判非空，`find` 那处用 `${TRIM_PKGTMP:?}`。
- 老版本向导残留的 `keep_workspace` 现在落进 `*)` 兜底分支，行为等同 `keep`，
  不会因为版本升级而误删。

用伪造的安装态跑过三种输入：`delete` 清掉 pid/log/tmp 且资源目录完好、`keep`
一个文件都不删、不设 `TRIM_PKGVAR` 时 `delete` 安全退出。

### manifest 的 desc 与 changelog

`desc` 原来那句「crush 是go语言编写的AI agent占用资源低」中英混排、语法不通。
改成一句能直接放在应用中心列表里的描述：Crush 编码代理的网页控制台，在浏览器里
管理项目工作区、与 AI 对话写代码，内置会话历史与多模型接入，占用资源低。

`changelog` 字段此前完全不存在，0.1.26 → 0.1.27 的更新说明在应用中心更新界面里
是空的。新增一条，把这次的四件打包改动与上一轮的功能修复（重启按钮、数据目录、
IM 状态、升级后拉起服务）写在同一句里，用「；」分隔（manifest 是 `key=value`
单行格式，不能换行）。

### 版本与产物

`template/manifest` 与命令行同时升到 0.1.27，`SIGN=1` 打两个架构：

| 产物 | 大小 | sha256 |
| --- | --- | --- |
| `ccrush_0.1.27_arm64_signed.fpk` | 36124051 | `ed57d7c539d51864e5177790f786195abd3eec455708e129a5242352efa5e867` |
| `ccrush_0.1.27_x86_64_signed.fpk` | 38803448 | `a14dad495744b6c4d888ee90208ac836d31bdc803799200373a275f43ba1559c` |

`selftest.sh` 25 项全过；两个包解包核对：`.bak` 0 个、`version=0.1.27`、
`desc` / `changelog` 齐全、`wizard/uninstall` 选项为 `['keep','delete']`、
二进制架构分别为 aarch64 与 x86-64、`META-INF` 签名在。

---

# 0.1.31 —— 聊天列宽与输入框高度、右侧栏三张卡下线、未注册 /api/* 兜底

前端已构建同步到 `web/` 并提交；后端 Go 改动已编译，新二进制已用 **rename 原子替换**
到位（`~/.local/bin/ccrush`），但**当前运行的进程仍是旧的**——生效需要重启服务，而
重启会连带杀掉 crush server、打断进行中的会话（见「后端修复」末尾）。尚未打包、未装机。

## 本轮改动

输入框与正文等宽同缘、输入框调高，并顺带修掉一个从未生效过的滚动条规则。

宽度与留白收进 `frontend/src/lib/chatWidth.ts`（新增）：正文（`MessageList`
内容盒）与输入框（`ChatPane` 列盒）共用同一个 `chatColumnClass()`。两者是同一
父容器的两个子块、可用宽度恒等，因此必然同步缩放；`Composer` 不再自己夹宽度。

错位的成因不是断点类型，而是**留白模型不一致**：正文的 `max-w-[820px]` 盒子里
含左右各 24px 内边距（净宽 772），输入框的 820 不含（留白挂在 `ChatPane` 外层），
于是输入卡比正文净宽多出 48px。

高度：`.composer-textarea` 的 `min-height` 26 → 60px（约两行半）、`max-height`
168 → 244px。同时修掉一个隐患——`Composer` 的自动增高原先在 JS 里硬夹 `168`，
与 CSS 的 168 叠成两道闸，只改 CSS 完全不生效（真正拦住的是脚本）；现在改由
`composerMaxHeight()` 读计算样式，CSS 成为唯一旋钮。

### 顺带修掉的既有 bug：滚动条隐藏从未生效

`styles.css` 里「有轮次刻度时隐藏原生滚动条」的 `.dsh-scroll-none` /
`-none-md` 原先写在 `@layer components` 内，而 `.dsh-scroll{scrollbar-width:thin}`
在**未分层**区。按 CSS 层叠规则，未分层永远赢过分层（不看书写顺序，也不看
特异性），所以这条隐藏**从来没生效过**：10px 滚动条一直占位，把居中的正文列往左
挤 5px，而输入列没有自己的滚动条、在完整宽度上居中，两者错开 5px。

把这几条移到未分层区（紧挨 `.dsh-scroll`）之后，无头 Chrome 实测 9 个场景
（1600/1440/1280/1100/900/768/480 × 右侧栏开合）正文盒与输入卡的左右缘差全部归零。

### 一次踩坑记录（值得留在坑库里）

`//` 注释**不能写在 JSX 的子节点位置**。在开标签的属性之间它是合法注释（词法
阶段跳过，仓库里大量这种写法），但落在子节点位置（上一个元素之后、下一个元素
之前）时它是**字面文本**，会原样渲染到页面上。`tsc --noEmit` 与 vite 构建都不
报错——它是合法 JSX，只是语义完全错了。

实际后果：往聊天区顶部塞进几行中文说明，窄视口下换行成块，手机上看就是「页面
撕裂成上下两半」（本轮就是这么踩到的，已回滚过一次再重做）。已加
`chatWidth.test.ts` 的守卫用例钉住这个形态，并含一条反向用例确认属性之间的
`//` 不会被误报。

同一处的第二个坑：`@container` 编译出的 `container-type: inline-size` 隐含
`contain: layout`，而消息行带 `content-visibility: auto`（同样隐含 paint
containment，`Dialog.tsx` 顶部记着它破坏祖先定位的账）。两者叠加会让长列表在
Chromium 上纵向重复绘制。**聊天区不要挂容器查询锚点**——对齐靠两侧同一份类名
就够了，不需要感知右侧栏的开合状态。

## 后端修复：未注册的 /api/* 不再伪装成 200 + HTML

`main.go` 的 `handleStatic` 对所有未知路径返回 `index.html` + **200**（SPA 深链需要它），
而前端 `apiFetch`（`lib/runtime.ts`）只在 `!res.ok` 时抛错，`JSON.parse` 失败后按既有
约定把响应体原样当对象返回。两件事叠在一起，「后端没有这个接口」就被伪装成「接口成功、
返回了一整页 HTML」：调用方拿到一个字符串当结构体用，表现为**面板空白或数据静默错乱**，
排查时完全看不出是路由缺失。

`schedule_route_test.go:12` 早就记着同一条（「漏注册……返回 index.html + 200，前端
normalizeSchedules 兜成空数组，表现为一个任务都没有，最难查」），但那里的对策是**逐条补
503 占位**——只能管住已知的十几条，每加一个前端调用就可能再踩一次。

改成在根上兜一层：`routes()` 末尾注册 `/api/` 子树，返回 404 + 带路径名的 JSON 错误。
Go 1.24 的 `ServeMux` 按最长前缀优先匹配，已注册的精确路径与更深子树（`/api/im/hook/`
这类）都照常命中自己的 handler，不受影响。

**这个坑今天已经在咬一条活跃路径**：`/api/history/subagent` 没有注册，实测返回
200 + 19KB HTML。`SubagentPanel` 调它做转录补拉，`apiFetch` 不抛错、把 HTML 当
payload 返回，`tr.lines` 于是是 undefined、`fold()` 折叠成空数组。面板当下仍能看到
内容，靠的是 WS 实时帧那一路（`merged = mergeSubagentChat(items, live)`）——受影响的是
**重开会话 / 刷新之后补不到历史子代理转录**，而不是整块坏掉。修复后这条会变成 404 +
一句人话，走 `catch` 分支进 `missing` 态，错误至少是真话。

### 三件不受影响、已逐一确认的事

1. **SPA 深链**：`/callback`（`lib/fnosAuth` 的 `AUTH_CALLBACK_PATH`）、
   `/oauth/mcp/callback`（`lib/mcpAuth`）都不在 `/api/` 子树下，浏览器导航进来照旧
   回落 index.html。把这两条变成 404 会直接打断 OAuth / 目录授权流程，所以兜底刻意
   只圈 `/api/`。
2. **已注册路由**：源码里注册的 **45 条 `/api/*`** 全部照常（从 `main.go` 源码
   regex 抽出来逐条比对，不是手写样例列表——手写清单迟早与 `routes()` 漂移）。
   比对用 `mux.Handler(req)` 只做匹配、不执行 handler：逐条发真实请求会让
   `/api/service/*` 去跑 systemctl、让一堆 handler 打假 crush 超时，测的既慢又无关。
   3 条子树模式（`/api/im/hook/`、`/api/runtime/lsps/`、`/api/service/`）额外补一个
   子路径一起测，共 48 次匹配检查。`/ws` 不在 `/api/` 子树下，天然不受影响。
3. **鉴权语义**：兜底套了 `g()`，与本项目「鉴权逐条手写包装」的口径一致。副作用是未登录时
   先拿到 401 而不是 404——不给未鉴权请求区分「这条路径不存在」和「存在但你没登录」。

### 验证

- 新增 `api_fallback_test.go` 4 个用例：未注册路径 404+JSON 且错误串带路径名、
  45 条已注册路由逐条不被兜底抢走（48 次匹配）、SPA 深链仍回落、未登录先 401。全部通过。
- **反向验证测试确实能抓回归**：临时删掉 `main.go` 里那段兜底再跑，立刻报
  `/api/git/status 状态码 200，期望 404`、`返回了 HTML（请求漏进了 SPA 兜底）`。
  测试里的 `webDir` 刻意放着真实 index.html —— 否则空目录也会得到 404，测试就抓不到
  真正的回归了。
- 全量 `go test ./internal/... .` 通过；`gofmt` 干净。
- 新二进制已就位、原文件已备份（`~/.local/bin/ccrush.bak-20261222-233252`）。
  **不须停服务也能替换文件**：`cp` 覆盖正在执行的文件报 `ETXTBSY`（text file busy），
  但 `mv`/rename 只改目录项、运行中的进程继续持有旧 inode，所以先 `cp` 到同目录
  临时名再 `mv -f` 覆盖即可，**服务不用动**。

### ✅ 上线与线上验证（12-23 00:05 重启后，已生效）

用户手动重启 `ccrush.service` 后（MainPID 3568028 → 993048），逐条实测：

| 请求 | 修复前 | 修复后 |
| --- | --- | --- |
| `/api/git/status`（带令牌） | 200 + HTML | **404** `{"error":"此接口在当前后端不存在：/api/git/status"}` |
| `/api/terminal/slots` | 200 + HTML | 404 + JSON（同上，含路径名） |
| `/api/mcp/auth/callback` | 200 + HTML | 404 + JSON |
| `/api/history/subagent` | 200 + HTML（静默失败） | 404 + JSON |
| `/api/health`、`/api/info`、`/api/skills`、`/api/schedules` | 200 JSON | **200 JSON（不变）** |
| `/`、`/callback`、`/oauth/mcp/callback` | 200 HTML | **200 HTML（不变）** |
| 未带令牌访问未注册 /api/* | 200 + HTML | **401**（兜底套了 `g()`，符合设计） |

重启后日志里立刻看到真实收益：`access GET /api/git/repos ... status=404`。
这条是 `useSidebarStore.loadRepos` 的空转请求（Git 面板删掉后它的产物已无人消费），
以前是 200+HTML 悄悄吞掉、现在是清楚的 404。**已确认不会弹错**：该函数有
`catch`（`useSidebarStore.ts:148-152`），失败时 `set({ repos: [], cwdRepo: "" })`，
与之前拿到 HTML 的净效果一致（`payload.repos ?? []` 同样得到空数组）。
待办里那条「`loadRepos` 无人消费」仍待处理（走选项 A 或 B 时一并清）。

### ⚠️ 生效要重启服务，而重启会打断当前会话（实测进程树）

`ccrush.service`（MainPID 3568028）是 crush server（3570265）的**父进程**，而 crush
server 又是我这个工具会话 shell 的祖先：

```
systemd --user (4044693)
  └─ ccrush (3568028)            ← ccrush.service 的 MainPID
       └─ crush server (3570265)  ← 本会话的 shell 挂在它下面
```

`main.go` 的 SIGTERM 分支里显式调了 `a.engine.Stop()`（注释写明「收到 TERM 时先停
引擎再退，不然会留孤儿」）。所以 **`systemctl --user restart ccrush.service` 会连带
杀掉 crush server，把正在跑的会话（包括我这次操作）一起打断**。上一轮我说过「重启
ccrush 不影响进行中对话」，那是**错的**——会话不在 ccrush 里，但在它拉起的 crush server 里。

**结论（已解决）**：这条修复要生效必须重启服务，而重启会打断当前会话，所以交由用户
在合适时机手动执行。**12-23 00:05 用户重启完毕，已验证生效**（见上面「上线与线上验证」）。
保留这段记录是因为「改完代码 ≠ 已上线」和「这个服务的重启会打断会话」两件事都值得以后
再遇到时直接查到。

## 前端测试失败清单（初测 51 个，全部为既有失败；已修 33，现剩 18）

> **进度更新（第三轮，12-23）**：第二类（文案 / 接口漂移）3 个已修：修完实测
> **18 failed / 2691 passed / 共 2709 例**，剩下的都是未处理的组（一 13 + 三 4 + 四 1）。
> 只改了测试断言，没有动源码。
>
> **进度更新（第二轮，12-23）**：`commands.pinned.test.ts` 的 5 个与 `ChatPane.test.tsx`
> 的 1 个已清零，**并且把 `/context` `/usage` `/goal` 三个 Claude CLI 专属功能的相关代码
> 一并删掉**（用户要求：直接删代码，不是只改测试）。
> 修完实测 **21 failed / 2688 passed / 共 2709 例**，剩余 21 个全是上表里未处理的组：
> 一 13（effortRestart 8 + sidebarFeatures 3 + Composer 权限模式 2）、二 3、三 4、四 1 ✓。
> 用例总数 2741 → 2709（−32 = `GoalRow.test.tsx` 9 + `transcript.tailGoal.test.ts` 9 +
> `normalize.test.ts` 的 goal describe 13 + `commands.pinned.test.ts` 删掉 goal argumentHint 那条 1）。
>
> 删掉的代码（共 20 个文件，+34 / −851）：
> - **/goal 整条链路**（Go 后端的 `/api/history/goal-tail` 占位一并删）——
>   `GoalItem` / `goalLabel`（`lib/model.ts`）、`GoalRow.tsx` + 它的 9 个测试、
>   `lib/transcript.ts` 的 `tailGoalItems`、`lib/transcriptRows.ts` 的
>   `goalStatusOf` / `goalRowWorthShowing` / `GoalStatus`、
>   `lib/normalize/index.ts` 的 attachment 分支、`lib/normalize/user.ts` 的 `/goal` 气泡还原、
>   `lib/sessionExport.ts` 的 `case "goal"`、`MessageList.tsx` 的 `case "goal"`、
>   `store/useAppStore.ts` 的 `attachTailGoal`、`transcriptRows.USER_INPUT_COMMANDS` /
>   `userSlashCommandText` / `slashCommandText`、`Icons.tsx` 的 `IconTarget`。
> - **菜单层**：`lib/commands.ts` 的注释、`lib/labels.ts` 的 `COMMAND_SHORT` 三条 +
>   `COMMAND_LABELS` 三条、`components/chat/commandIcons.tsx` 的三条图标、
>   `frontend/AGENTS.md` 的白名单说明。
>
> 保留未动（不属于这三个命令）：`stop_hook_summary` 的展示（它服务任何 prompt Stop
> hook，不限 goal）、`lib/usage.ts`（token 用量显示，与 `/usage` 命令无关）。
>
> `stop_hook_summary` 的文案里原本还写着「可以 /goal clear 后手动继续」——`/goal` 已删，
> 那句话会指着不存在的命令。已删掉该指引，并把「设置的目标不会因此丢失」一并改成中性
> 的「下一轮会再试」；`normalize.test.ts` 的对应断言从 `toContain("/goal clear")` 改为
> `not.toContain("/goal")`。

基线核对：把本轮改动 stash 掉跑同一批，失败文件集合与失败用例名逐项相同，
本轮引入的新失败为 **0**。初测 51 failed / 2695 passed（基线 51 / 2684，
+11 为新增的 `chatWidth.test.ts` 用例）。

> **进度更新（本轮已做）**：`RightSidebar.test.tsx` 那 **24 个失败已清零** —— 删掉
> 被砍三张卡的可达性代码，并把仍然有效的用例（拖拽重排、关闭回落、刷新恢复、分栏
> 归属）改用**文件标签**重写，只真删了纯终端/轨迹行为的那几条。修完实测降到
> **27 failed / 2714 passed / 共 2741 例**。账目：用例总数 2746 → 2741，净 −5
> （`RightSidebar.test.tsx` 62 → 58，删轨迹跳转整组 3 条等；`rightTabs.test.ts`
> 24 → 23，终端/轨迹断言改用 file 标签表达 + 新增旧存档兜底守卫）。
> 分类构成随之变为：一 **19**（原 43 − RightSidebar 24）、二 3、三 4、四 1，合计 27 ✓。

### 一、功能已收窄，测试没跟上（原 43，现剩 19）

源码是有意改的，**该改测试、不该改代码**：

| 组 | 数 | 证据 |
| --- | --- | --- |
| ~~`RightSidebar.test.tsx`~~ | ~~24~~ **已修** | `startCards` 只剩 1 张卡（files），Git / 终端入口已从开始页移除。本轮删除三张卡的可达性代码，并把仍有效的用例（拖拽重排、关闭回落、刷新恢复、分栏归属）改用文件标签重写——只真删了纯终端/轨迹行为的用例。详见下节 |
| `effortRestart.test.ts` | 8 | commit `713b21d` 写明：跨提供商 / 容量切换原先走 `restartSession`（DELETE + `POST /api/session`），但 ccrush 的 resume 只做查询、不会应用新模型，改为统一走 WS `model` 命令。`applyEffortChange` 现在只更新本地状态。测试仍在断言 `DELETE` + `resume` |
| ~~`commands.pinned.test.ts`~~ | ~~5~~ **已修** | `PINNED_COMMANDS` 只剩 `compact`。已改断言，并把 `/context` `/usage` `/goal` 三个 Claude 专属功能的代码整条删掉（见上面的第二轮进度） |
| `sidebarFeatures.test.ts` | 3 | `FEATURE_KEYS = ["skills","schedules"]`，测试期望 `plugins` / `history` |
| ~~`ChatPane.test.tsx`~~ | ~~1~~ **已修** | 与 `commands.pinned` 同源（白名单收缩后 `compact/context/usage` 只剩 `compact`） |
| `Composer.test.tsx`（权限模式） | 2 | `NATIVE_PERMISSION_MODES = ["default","bypassPermissions"]`，注释：crush 只有两档，`acceptEdits` / `dontAsk` 会被后端静默折回 default。测试还在找「不询问」选项 |

### 二、只是文案 / 接口漂移，改断言即可修（3 个）—— **已修**

- `AdvancedConfig.test.tsx`（2）：**根因是 `PUT` 被 `apiFetch` 降级成 `POST`**
  （`lib/runtime.ts` 的 `degradeUnsupportedMethod`：老 WebView 发不出 PATCH/PUT 的
  请求体，`/api/runtime/config` 在后端同时接受 PUT/POST，所以列入别名表）。
  测试还在按 `method === "PUT"` 找调用 / 造 502，于是「保存成功」那条断言找不到 put、
  「保存失败」那条根本没触发 502。修正前我（上一轮）在档案里写的是「路径带
  `?scope=1` / 文案加了 `${item.key}` 前缀」——**错的**，实测 `CALLS>>>` 打印出来的
  调用是 `{"method":"POST","path":"/api/runtime/config","body":{...}}`，路径上没有查询串。
  改法：测试里 `PUT` → `POST`（含 stub 里的方法判据），断言本身不动。
- `SkillsSettings.test.tsx`（1）：写入路径从 `.claude/skills` 改成
  `.crush/skills`（`SkillsSettings.tsx:386`；后端 `skills.go` 的新建/覆盖也落到
  `<ws>/.crush/skills`），测试正则仍是 `/data/other/.claude/skills`。改断言即可。
  **另发现一处同源漏改（已修）**：`SkillImportDialog.tsx:263/266` 的「写入
  <target>/.claude/skills」还是旧路径（没有测试盯着它），已改成 `.crush/skills`；
  文件头注释第 9 行同步改。后端 `skillRoots` 的 writeRoot 就是 `<ws>/.crush/skills`
  （`skills.go:74`），`SkillsSettings` 那页的文案也是这么写的。

### 三、飞牛入口被误删，恢复代码即可修（4 个）

**这一类不是测试过期，测试守的是对的行为**（用户明确要求保留飞牛添加菜单）：
`Composer.test.tsx` 的「Composer 添加菜单」整组 4 条 —— 「+」打开菜单分三组、
从飞牛选中图片读成附件、选中非图片/PDF 只写路径引用、不在飞牛宿主里时给出提示。
成因与恢复方案见下面待办 1。

### 四、待人工确认，可能是真 bug（1 个）

`ModelsSettings.test.tsx`（1）：源码里提示文案确实存在
（`ModelsSettings.tsx:707`「认证方式已改成 Bearer；保存后对话才会用上」），
正则也能匹配，但测试 DOM 里没渲染出来 → `authNotice` 没被设置。可能是探测流程
改动后这条路径断了，也可能是测试的触发方式过期。需要跑一次真实「验证模型」
流程看后端返回才能定。

## 未完成（下轮）

1. **恢复「+」添加菜单里的飞牛入口（用户明确要求保留）** —— 这一条**不是测试
   过期，是功能被误删**，对应上面分类「三」那 4 个失败。
   `Composer.tsx:782` 那句注释「『从飞牛选择』依赖飞牛宿主桥接；本机是普通
   浏览器，入口已移除」是以本机开发环境为由摘掉真机需要的入口：本应用最终打包
   成 fpk 装在飞牛 NAS 上跑，宿主里 `fnosHostAvailable()` 为 true，「从飞牛选择」
   是必需入口。
   实现其实**整条都还在**——`pickFromFnos`（`Composer.tsx:672`）、
   `fnosPickable`（761）、`lib/fnos.ts` 的 `pickFnosFiles` /
   `classifyPickResult` / `classifyPickPaths` 全部健在，`@` 文件引用路径的飞牛
   行也仍可达（`useMention.ts:164` 插入首行、`:219` 派发，由
   `fnos: fnosPickable` 门控），**唯一丢的就是 `addItems` 里那一条菜单项**。
   恢复方式：按 `fnosPickable` 条件把该项加回 `addItems`（宿主里显示、非宿主里
   不显示，而不是整条删掉）。对应 4 个测试随之转绿（「+」分组、选中图片读成
   附件、非图片只写路径引用、不在宿主里给提示且不新增附件）。

2. **确认「打开目录」在飞牛宿主下可用（用户明确要求保留）** —— 现状有三处，
   需要确认指的是哪些：
   - `TopBar` 的「在飞牛文件管理器中打开工作区」（`TopBar.tsx:379` 附近）：代码
     在，但受 `canRevealInFnos({ path, channel, inHost: fnosHostAvailable() })`
     门控（`ChatPane.tsx:634`），非宿主环境下整个按钮不渲染。真机宿主里应可见，
     需在飞牛上实测确认。
   - `FilesPanel.revealEntry`（打开所在文件夹，`FilesPanel.tsx:307`）：代码在，
     同样走 `openFnosFileManager`。
   - 「设置 → 目录」（`DirsSettings`）：注释明确写了**刻意不做**「打开目录」
     （「这一页回答的只有一个问题：claude 现在能碰哪些目录」）。若用户要的是
     这一页也能打开目录，那是推翻原设计决定，需要先确认。

3. 上表「一」里**剩余 19 个**既有失败（effortRestart 8、commands.pinned 5、
   sidebarFeatures 3、Composer 权限模式 2、ChatPane 1；`RightSidebar` 那 24 个
   已随三张卡一并清完）：按功能分组删掉或标注 skip 并写明原因。它们
   锁的是已不存在的交互，留着只会让人误以为产品坏了。

4. 上面分类「四」的 `ModelsSettings` 1 个：查清 `authNotice` 为何没被设置。

5. ~~`RightSidebar.tsx:1240` 的注释「四张功能卡片」与代码（1 张）不符，顺手改掉。~~
   **本轮已完成**：随三张卡删除一并改掉，现在该处写的是「开始页只有一张卡
   （Git / 终端 / 轨迹已下线）」，`+` 按钮与分栏说明里的「四个入口」也同步更正。

6. `ChatPane` 的推理档位确认框文案说「切换后会重新加载编码代理的模型配置」，
   但 `applyEffortChange` 已不再重启进程（只记进会话记录）。提示与实现不符，
   值得核实：只改档位时是否真的生效，还是要等下次起进程才生效。

7. `rest.go` 仍硬编码 `"claude_installed": true`（0.1.13 那轮就记过），前端已无
   消费方，可删。

### 被砍的三张卡遗留的孤儿代码与 77 个绿测试（暂不删除，留档待查）

右侧栏开始页原来有四张卡片，本轮删掉了 Git / 新建终端 / 执行轨迹那三张（开始页只剩
「工作区文件」一张）。删除只动了**入口与可达性**（`RightSidebar.tsx` 的三个渲染分支、
`openTab` 的 terminal 分支、`KIND_ICON`、`tabLabel` 分支、`closeOnJump`、以及
`lib/rightTabs.ts` 里的 `RightTabKind` 与运行时白名单 `KINDS`）。

**组件本身与它们的测试一个都没删**，所以下面这些文件仍在、测试仍在跑且全绿。但它们
守护的代码**已经没有任何非测试消费方**——入口没了，模块成了孤儿：

| 生产模块 | 行数 | 现存非测试消费方 | 守护它的测试 | 用例数 |
| --- | --- | --- | --- | --- |
| `components/right/GitPanel.tsx` | 1349 | **无**（`FilePreview.tsx:207/250`、`FileTabPanel.tsx:67` 只是注释提到它） | `components/right/GitPanel.test.tsx` | 18 |
| `components/right/TerminalView.tsx` | 231 | **无**（`RightSidebar.tsx:212` 只剩注释） | `components/right/TerminalView.test.tsx` | 1 |
| `components/right/TracePanel.tsx` | 347 | **无**（`lib/trace.ts` 反过来只被它引用） | `components/right/TracePanel.test.tsx` | 6 |
| `lib/trace.ts` | 359 | **无** | `lib/trace.test.ts` | 14 |
| `lib/gitGraph.ts` | 201 | 只被 `GitPanel` | `lib/gitGraph.test.ts` | 19 |
| `lib/gitIssue.ts` | 83 | 只被 `GitErrorBar`、`useGitRepo` | `lib/gitIssue.test.ts` | 9 |
| `store/useGitRepo.ts` | 526 | 只被 `GitPanel` | （无独立测试，见 `store/gitWatch.test.ts`） | — |
| `store/gitWatch.ts` | 121 | 只被 `GitPanel`、`useGitRepo` | `store/gitWatch.test.ts` | 5 |
| `transport/terminal.ts` | 210 | 只被 `TerminalView`（`lib/runtime.ts` 里的是 `terminalWsUrl` 工具函数，另一回事） | `transport/terminal.test.ts` | 3 |

**合计 77 个仍然通过的用例**（18+1+6+14+19+9+5+3 = 75，另加 `store/eventBranches.test.ts`
里 `git.changed` 那 2 条走 `applyEvent → notifyGitChanged` 的链路用例，合计 77）。

它们各自测什么（将来要恢复功能时，这是现成的验收清单）：

- `GitPanel.test.tsx`（18）：移动端安全区、差异预览只读不摆暂存按钮、换行开关、提交
  详情与差异分页、空仓库历史只请求一次、拉取中文案、多仓库 chip、分栏后各看各的仓库、
  Git 故障提示（走 `GitErrorBar`）、提交图泳道与 ref 分档、加载更多去重、查看分支不 checkout。
- `lib/gitGraph.test.ts`（19）：提交图泳道布局算法（纯函数）。
- `lib/trace.test.ts`（14）：`traceTurns` 10 条（轮次/泳道/步骤表）、`spanGeometry`、
  `formatSpanMs`；另有 2 条在 `describe("normalize 为轨迹补的两个字段")` 下，测的其实是
  `lib/normalize` 补的 `doneAt` 与模型名两个字段——**这两个字段只有轨迹面板在读**，
  删轨迹时它们会一起变成没人读的字段。
- `lib/gitIssue.test.ts`（9）：Git 错误分类文案（纯函数，只服务 `GitPanel`/`GitErrorBar`）。
- `TracePanel.test.tsx`（6）：轮次/泳道/步骤表、点一步写 `scrollRequest`、点一步调
  `onJump`、切轮次与开子代理不触发 onJump、子代理入口、无对话空态。
- `store/gitWatch.test.ts`（5）：`useGitRepo` + `git.changed` 推送（刷状态/分支/历史）、
  cwd 不匹配丢掉、已非仓库不再拉、两个面板各选仓库、并发共用一条 log。
- `transport/terminal.test.ts`（3）：建连前 `/api/terminal/slots` 名额（满则不开 WS、
  有名额照常、接口不可用放行）。
- `TerminalView.test.tsx`（1）：只测底栏安全区。

**三条已成的连带影响（下轮该先处理这几条，成本低、可逆）**：

1. **`store/useAppStore.ts` 里的 gitWatch 管道在空转**：它仍 import 并调用
   `sendGitWatch`（约 1091 行）、`watchedGitCwds` + `notifyGitChanged`（约 1100 行）、
   `attachGitWatchVisibility`（约 1110 行）、以及 `applyEvent` 里对 `git.changed` 的
   转达（约 3906 行）。但唯一的订阅方 `subscribeGitChanged` 只在 `store/useGitRepo.ts`
   里，而 `useGitRepo` 又只被 `GitPanel` 用——于是后端每 3 秒的 git 变更推送照发，
   **前端没有任何人在听**。用户看不到 Git 面板（入口已删），却还在付这份轮询的代价。
2. **`useSidebarStore.loadRepos` 每次切工作区仍发一次 `/api/git/repos`**：它产出的
   `repos` / `cwdRepo` 只被 `useGitRepo` 读，GitPanel 没了之后就是一次无人消费的请求。
3. **`lib/model.ts` 里「只给轨迹面板用」的字段**现在没有读取方：`Item.model`
   （`lib/model.ts:112` / `:127`，注释写着「轨迹按它标泳道」）由
   `lib/normalize/assistant.ts:71` 一带写入，只被 `lib/trace.ts:193/205/207` 读；
   `ToolItem.doneAt`（`lib/model.ts` 内，`lib/normalize/user.ts:126` 写入）只被
   `lib/trace.ts:232/233` 读。两者都属于「写了没人读」的死字段。

**处置选项（下轮择一）**：

- **A｜只止血**：删掉上面三条连带（gitWatch 管道、`loadRepos` 请求、轨迹专用字段），
  组件与 77 个测试原样保留。风险最低、可逆，适合「这三张卡只是暂时下线」的判断。
- **B｜全删**：连带删掉 9 个生产模块（约 3427 行）+ 77 个测试 + `package.json` 里的
  `@xterm/xterm`、`@xterm/addon-fit` 两个依赖，并清掉 `styles.css` 里 `.ccweb-term`
  两条规则与 `lib/shortcuts.ts:126` 那条「焦点在终端里」的守卫（`TerminalView` 删掉后
  它恒为 false）。适合「这三张卡永久不再需要」的判断。
- **C｜恢复其中某一张**：见下面「三张卡的可恢复性」——**只有执行轨迹真能靠恢复入口
  复活**，Git 与终端还必须先补后端。

### 三张卡的可恢复性（重要修正）

上一轮把选项 C 写成「把入口加回来，那 60 余个用例立刻重新变成有效覆盖」，
**这个判断对 Git 面板和终端是错的**。本轮核实后端路由后更正：

| 面板 | 依赖的后端接口 | Go 侧是否实现 | 恢复入口能否让它工作 |
| --- | --- | --- | --- |
| `GitPanel` | 12 个：`/api/git/{status,diff,log,show,commit,stage,unstage,discard,branches,checkout,pull,repos}` | **从未实现**（`git log -S'/api/git' -- '*.go'` 为空；路由表里也没有） | **不能**。得先在后端实现整套 git API |
| `TerminalView` | `/api/terminal/slots` + `terminalWsUrl` 的 WS 端点 | **从未实现** | **不能**。得先实现 PTY 网关 |
| `TracePanel` | **零 HTTP 调用**，纯从已有会话数据（`lib/trace.ts` 读 `Item` 列表）推导 | 不需要后端 | **可以**，是三张卡里唯一入口一加就通的 |

所以这三张卡当初被砍，原因大概是「后端没有，点了也没用」，不是随手删的。
实测证据（当前线上）：

```
/api/git/status        HTTP 200  <!doctype html>   ← SPA 兜底，不是 JSON
/api/terminal/slots    HTTP 200  <!doctype html>
```

**这同时意味着：上面「A / B 二选一」的前提变了。** 如果 Git / 终端打算哪天真的接后端，
保留（A）有意义；如果确定这套 ccrush 永远只跑 crush 引擎、不做 Web 端 git/终端，
那 B（全删）更干净——因为它不是「暂时藏起来的功能」，而是**从来没有后端的空壳**。

**需要先确认的问题（更新）：Git / 终端这两张卡，将来是否打算给 ccrush 补后端？**
- 打算补 → 走 A（只止血空转，代码与 77 个用例都留着当验收清单）
- 不打算补 → 走 B（连同 3427 行、77 个用例、`@xterm/*` 依赖一起删）
- 执行轨迹无论哪种情况都可以单独恢复入口（不需要后端）


---

# 0.1.32 —— 收紧 re-claim：只在启动、手动 start/reload、添加工作区时跑

日期：2026-12-23
仓库：`crush-ui`（commit 45f762c）
部署：新二进制已编译并替换 `~/.local/bin/ccrush`，`ccrush.service` 已重启生效（PID 1736964）。尚未打包、未装机。

## 问题

日志里每分钟一条 `re-claim 完成：成功 2，跳过 0，失败 0（共 2 个授权目录）`
（12-23 00:00:09～00:05:10 连续 6 条），把一次性启动动作变成永久后台写，
日志噪音盖过真信号。

## 根因

30 秒的 `loopReclaim` 早在 `c9b5f7d` 就删掉了，但留下几处「按需补 claim」兜底：

- `rest.go:workspacePayload` 在 `ListWorkspaces` 返回空列表时跑整表 `reclaimWorkspaces`；
  页面/客户端周期性刷新时读到空表就再刷一次，实测每分钟一条。
- `im_bridge.go:startTurn` 入站取工作区失败时跑整表 `reclaimWorkspaces`。
- `settings_llm.go:readModelsView` 取工作区失败时跑整表 `reclaimWorkspaces`。

这些兜底把「读路径」变成了写路径，且与「crush 注册表可能暂时为空」的瞬时状态
叠加，形成稳定的周期性写。

## 改动（7 个文件）

- `rest.go`：`workspacePayload` 去掉空表补 claim，纯只读。
- `im_bridge.go`、`settings_llm.go`：失败的兜底从整表 `reclaimWorkspaces` 改成只针对
  `preferPath` 单点 `CreateWorkspace`（幂等），不刷整表。
- `schedule_run.go`、`workspace_claim.go`、`main.go`：更新注释，确立整表 re-claim
  只在三个时刻跑一次：
  1. ccrush 启动（`engine.ensureEngine` 拉起/接管引擎后）；
  2. 服务面板手动 start / reload，以及引擎崩溃被本服务拉起后的认领；
  3. 用户添加新工作区（`handleWorkspaceAdd` 当场 claim 该目录）。
- `workspace_claim_test.go`：新增 `TestWorkspaceReadDoesNotReclaim`，断言连续 3 次
  读工作区列表不会发任何 claim POST。

保留的整表调用点只有 `engine.go:498/575/589` 与 `service_api.go:269/291`；
`schedule_run.go:resolveWorkspace` 与 `handleWorkspaceAdd` 原本就是针对单个 path 的
幂等补认领，不刷整表。

## 验证

- `GOMODCACHE=~/WorkBuddy/crush-deploy/.gomodcache GOCACHE=~/WorkBuddy/crush-deploy/.gocache go test ./...` 全过；`go vet ./...` 无输出。
- `go build -trimpath -ldflags '-s -w' -o ~/.local/bin/ccrush .` 编译成功（8.5 MB），重启 `ccrush.service`。
- 00:57:15～01:00:16 观察 3 分钟：`re-claim` 与 `tick session` 均为 0 条，`/api/health` 返回 200。

---

# 0.1.32 —— 升级内置 Crush 引擎至 v1.2.1、适配 /v1 协议、技能与自定义命令进 `/` 菜单

日期：2026-12-25
仓库：`crush-ui`（remote `git@github.com:redbrotherchen/ccrush.git`）
产物：`ccrush_0.1.32_{arm64,x86_64}_{signed,nosign}.fpk`

## 背景

上游 Crush v1.2.0 / v1.2.1 新增 ACP 协议（编辑器侧 `crush acp`，ccrush 走 HTTP `/v1` 不需适配），
同时收紧了 `/v1` API 并新增若干能力。本版把内置引擎从 v1.1.0 升到 v1.2.1，并做相应适配。

## 协议适配与修复

- `internal/events`：补齐 v1.2.0 新增事件常量（`shell_progress` / `prompt_queue_changed` /
  `terminal` / `resync`），SSE 重连支持 `Last-Event-ID` 续传。
- `internal/crushapi/client.go`、`rest.go`：`PUT /v1/workspaces/{id}/sessions/{sid}` 改为只发
  `{"title": "..."}`（v1.2.0 起发送完整 Session 会 400）。
- `hub.go`：`multiedit` 保留在自动放行白名单（v1.2.0 起已合并进 `edit`），兼容旧引擎。
- `settings_llm.go`、`engine.go`、`internal/crushapi/configfile_{unix,other}.go`：
  v1.2.0 起 `/config/set` 对 `providers.<id>.*` 返回 403，provider 保存改为按上游同款 flock +
  原子写全局 `crush.json` + SIGHUP 重载引擎；`GET /config` 的 `api_key` 变成 `"[redacted]"`，
  回读时不再把哨兵当真实密钥发出去。`config/provider-key` 仍可用，`config/refresh-oauth` 未接入。
- `rest.go`：`/api/info` 的 `version` 从硬编码 `"crush-webui 0.1"` 改为构建期注入的
  `main.ccrushVersion`（`crush-webui v0.1.32`），关于页去掉多余的 `v` 前缀；前端 `build.sh`
  从 git tag 注入 `CCWEB_VERSION`。

## 新功能

- `/` 菜单显示技能与自定义命令：`skills.go` 的 `slashCommandEntries` 汇总磁盘技能与上游
  `/v1/workspaces/{id}/commands`，`hub.go` 填入 `session.snapshot` 的 `init.commands`；
  新增 `GET /api/commands` 转发上游自定义命令。
- 未接入的 v1.2.0 新增端点：`/v1/projects`、`/v1/workspaces/{id}/files`、provider 用量/额度、
  服务端终端、prompt 队列、`/mcp/resources`、`/commands` 之外的 host 能力（如 `/sessions/{sid}/host`）。

## 上游版本对照：v1.0.0 / v1.1.0 未收紧，变化发生在 v1.2.0

逐 tag 核对 `internal/server/config.go`、`internal/backend/events.go` 与
`internal/config/redact.go` 的结论（避免把 v1.2.0 的破坏性变更误记到更早版本）：

| 版本 | `POST /config/set` | `GET /config` 的 `api_key` | provider 配置读写 |
| --- | --- | --- | --- |
| v1.0.0 | 任意 JSONPath，无白名单（`config.go:11` 直接 `SetConfigField`） | 返回明文（`backend/events.go:219` 直接 `Cfg.Config()`） | ccrush 原 `config/set` 写 `providers.<id>.*` + `config/provider-key` 写密钥，可用 |
| v1.1.0 | 同上，无白名单 | 同上，明文 | 同上，可用 |
| v1.2.0 / v1.2.1 | 5 键白名单，其余 403（commit `fb35022fd`「sec(server): keep credentials server-side in client/server mode (#4720)」，2026-12-17） | 全部 secrets 变 `"[redacted]"`（新增 `internal/config/redact.go`） | 必须按本文方案改为直接写配置文件 + SIGHUP 重载 |

`config/provider-key` 端点在三个版本都存在；v1.2.1 相对 v1.2.0 只多了内置
`cyberpunk` 主题，无 API 变化。因此旧版 ccrush 在 v1.0.0 / v1.1.0 上保存
provider、切换模型一直正常，只有升到 v1.2.1 才触发白名单 403 与脱敏哨兵问题。

## 「设置 → CLI → 配置写入」白名单变更（重要）

上游 `internal/server/config.go` 把 `POST /v1/workspaces/{id}/config/set` 收紧为 5 个 TUI 偏好键
白名单，其余键一律 403（防止通过 API 路由凭据或执行命令）。因此 `runtime.go` 的
`writableConfigKeys` 由原来的 17 个键收敛为 4 个，并去掉对 Web 无效的 `options.tui.active_theme`：

- **保留（3 个）**：`options.notifications`、`options.tui.mouse`、`options.tui.transparent`
- **新增（1 个）**：`options.default_mode`（中文名「默认启动模式」，缺省 `normal`；
  `yolo` 跳过审批但拒绝危险命令，`sysadmin` 跳过审批且放行一切；日常切换权限请用「默认权限」）
- **本次取消/暂不显示的 14 个**（旧版本前端 `AdvancedConfig.tsx` 的 `KEY_LABEL` 仍保留中文说明，
  若未来改为直接写配置文件 + SIGHUP 重载，可整批恢复）：

| 键 | 中文名 | 说明 |
| --- | --- | --- |
| `options.request_timeout` | 请求超时（秒） | 模型请求空闲超时 |
| `options.max_background_jobs` | 后台任务上限 | 并发后台 shell 数 |
| `options.tui.completions.max_depth` | 补全深度 | 路径补全递归层数 / `ls` 工具深度 |
| `options.tui.completions.max_items` | 补全条数 | 补全列表最大条数 |
| `options.disable_metrics` | 关闭使用统计 | 停止上报匿名统计 |
| `options.disable_default_providers` | 忽略内置模型提供商 | 只使用自定义 provider |
| `options.tui.compact_mode` | 紧凑模式 | TUI 行距留白 |
| `options.tui.nerd_fonts` | Nerd Font 图标 | 强制开关图标字形 |
| `options.data_directory` | 数据目录 | 会话与配置存放位置（仅全局生效，需重载引擎） |
| `options.initialize_as` | 初始化文件名 | `crush init` 生成的上下文文件名 |
| `options.tui.scrollbar` | 滚动条 | 聊天区滚动条策略 |
| `options.tui.exit_banner` | 退出横幅 | 退出 TUI 横幅样式 |
| `options.tui.diff_mode` | Diff 模式 | 并排 / 上下对比 |
| `options.attribution.trailer_style` | 提交署名风格 | 生成提交信息的署名行 |

这 14 个键在 v1.2.1 上经 `/v1/config/set` 保存会 403，故从界面撤下，避免「点保存才报错」。
另外 `options.tui.active_theme`（TUI 主题名）对 Web 无效，未纳入白名单。

## 验证

- `go test ./...`、`go vet ./...` 全过；前端 `tsc --noEmit` 与相关 vitest 用例全过。
- 本地起真实 `crush v1.2.1` + ccrush 端到端验证 provider 保存落盘、`/api/info` 版本输出。
- `ccrush-fpk-build/selftest.sh` arm64 生命周期 25/25 通过；双架构签名包解包核对引擎版本 v1.2.1。

---

# 0.1.34 —— IM 消息桥停止态如实显示、拒绝残余消息

日期：2026-12-25

## 问题

手动停止消息桥后，界面仍显示渠道「可收可回」，QQ 开放平台侧仍显示机器人在线。

## 根因

- `imBridge.Describe()` 的 `active` / `reply_ready` 只按「渠道构造成功」判定，与
  `running` 无关；停止后凭据仍在、渠道表没清，状态接口照旧报「可收可回」。
- `imBridge.Stop()` 只 cancel 长连接 ctx，QQ wss 读帧返回前仍可能把断线前抓到的
  消息交给 `accept`；HTTP 回调入口 `/api/im/hook/*` 也没有检查运行态。

## 改动

- `im_bridge.go:accept`：桥停止时丢弃 `qqbot` / `dingtalk` 残余入站消息。
- `im_bridge.go:Describe`：桥停止且配置过 `qqbot` / `dingtalk` 长连接渠道时，所有渠道
  报 `active=false` / `reply_ready=false`（保留 `last_error` 便于排障），与「消息桥未运行」一致。
- `im_api.go:handleIMHook`：桥未运行时对回调返回 `409 消息桥未运行`（4xx 避免平台重试）。

## 验证

- `go test ./...`、`go vet ./...` 全过；新增/更新停止态回归用例。

---

# 待调研（未做）—— 右侧栏打开文本文档（md / txt / json / config / conf）的预览/编辑

日期：2026-12-23　状态：**只做了可行性调查，未实施**（用户明确「暂时不做了」）

## 结论

**可行，但要分两半看**：预览/浏览**现在就已经有**（不用做）；
「编辑保存」是唯一的新工作量，需要后端新增一个通用写文件接口（今天后端一条都没有）。

## 现在已有什么（实测 + 读码）

- 右侧栏已有「文件」面板（文件树 + 搜索，`components/right/FilesPanel.tsx`）和
  **每个文件一个标签**（`FileTabPanel.tsx`，从对话正文点路径开），两者共用
  `FilePreview.tsx`。
- 类型分派在 `frontend/src/lib/workspace.ts:385` 的 `previewKind()`：
  `md/markdown` → markdown（**源码 / 渲染可切，默认先给源码**）；
  `html` → 源码 + `sandbox=""` iframe；其余（含无扩展名）**一律落到 `text`** ——
  带行号的源码视图 + 自动换行开关。所以 `txt` / `json` / `config` / `conf`
  **已经就是 text，不需要新增类型**。
- 读取走 `GET /api/fs/file`（`rest.go:1016` `handleFsFile`）：最多读 1MB
  （`rest.go:1033` `maxPreview = 1 << 20`），出现 NUL 字节判 `binary` 不给正文；
  前端只渲染前 3000 行（`FilePreview.tsx:15` `MAX_PREVIEW_LINES`）。
  这条已实现、有测试。
- ⚠️ 现存坏点（与文本类无关，但同一条链路）：图片 / PDF 走 `/api/fs/raw`
  （`FilePreview` 的 `rawFileUrl`）、Office 走 `/api/fs/blob`，
  **这两个在本后端还是 503 占位**（`main.go:498` 那张表里；实测
  `/api/fs/raw`、`/api/fs/blob` 均 503）。所以今天那几类预览是坏的，
  只有文本类能看。
- 入口容易找不到：文件树里点一下是**在树内预览**（带返回键，`FilesPanel` 的
  `onBack`）；对话正文里点路径会开**独立文件标签**（`requestOpenFile`，
  `FileTabPanel`）。

## 若要做「编辑」要补什么

**后端**：`handleFsFile` 只读，**不看 method** —— 没有通用的写文件接口；
现有写能力只有 `PUT /api/skills/doc`（只写 SKILL.md，`skills.go:346` `skillWrite`）
与 `/api/runtime/config`（只写 crush 白名单键）。新增一个写接口的要点：

1. **必须用 POST**（或把新路径加进 `degradeUnsupportedMethod` 的别名表）：
   老 WebKit WebView 发不出 PATCH/PUT 的请求体（`lib/runtime.ts:187`）。
   今天刚被这条咬过 —— `AdvancedConfig.test.tsx` 的两个失败就是它。
2. **软链校验**：`safeJoin`（`rest.go:957`）只做字符串前缀判断，**不解析符号链接**；
   读的时候问题不大，写的时候可以让 `Lstat` 查一次软链并拒绝 —— `skillWrite` 里
   有现成先例（`skills.go:381`）。
3. **并发**：crush agent 也在同一目录写文件 → 建议做乐观锁（回传 mtime/size，
   不一致回 409 让用户重载），别静默覆盖。
4. **原子写**：临时文件 + `Rename`（`skillWrite` 已是这个模式），并保原文件权限位。
5. **守卫**：`truncated: true` 的文件**必须禁止保存**（否则把 1MB 之后的内容静默
   截掉）；二进制（NUL）拒绝；大小上限；非 UTF-8（GBK 等）拒绝 —— 现在是按字节转
   string，回写会毁文件；保留原换行风格（CRLF）。
6. 鉴权照例套 `g()`；`/api/` 兜底是前缀匹配，注册了就生效。

**前端**：`FilePreview` 加「编辑态」（一个 textarea 就够）。`SkillsSettings.tsx`
里有同款交互可抄（未保存 / 已保存 / 放弃修改确认，`dirty = draft !== doc.content`）。
再加保存 / 取消按钮与冲突提示；md 保存后可切回渲染。

## 工作量

后端接口 + 测试约 100–150 行，前端编辑态 + 测试 150–250 行，半天到一天。
**建议第一版只放行文本白名单扩展名**（md / txt / json / yaml / conf / ini …），
排除 `.git` 等目录 —— 「能改文件」≠「能改任意文件」。
