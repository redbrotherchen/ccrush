# ccrush

把 [Charm Crush](https://github.com/charmbracelet/crush) 的 HTTP/SSE API 包装成 **ccweb（claudecode-webui）契约**的单二进制 Web 客户端。

一个进程干三件事：

- 托管前端静态包（`web/`，ccweb 的 React 构建产物）；
- 提供前端期望的 `/api/*` REST 与 `/ws` WebSocket 契约；
- 把这些调用翻译成 crush server 的 `/v1/*` 请求与事件流。

于是本机跑着 `crush server` 时，手机/平板打开浏览器就能用自己的 agent：列工作区与会话、看流式输出、发消息、审批工具权限、中断运行、翻文件树与技能列表。

> 非 Charm 官方项目。前端来自 ccweb，crush 本体为 FSL-1.1-MIT；本仓库只做适配后端，不含 crush 源码。

> **维护状态：看情况随缘。** 这是个人自用的改动，顺手开源给需要的人。不承诺修 bug、不跟进上游版本变化，issue / PR 可能长期不看或直接关。要用就 fork 走，按你自己的环境改；改坏了也自己修。

## 架构

```
手机 / 桌面浏览器
      │  /api/*  REST   +   /ws  WebSocket（ccweb 契约）
      ▼
   ccrush（单 Go 二进制，默认 127.0.0.1:8090）
      │  /v1/*  HTTP   +   /v1/.../events SSE
      ▼
   crush server（crush server -H tcp://127.0.0.1:18730）
      │
      ▼
   本地 agent / 工作区 / 会话
```

帧翻译（WebSocket → 前端）：

| 帧 | 含义 |
| --- | --- |
| `session.snapshot` | 会话全量快照：消息、忙碌态、待审批列表 |
| `session.ready` | 运行结束/可发送（停止按钮靠它复位） |
| `session.state` | 忙碌态变化 |
| `content_block_delta` / `thinking_delta` | 流式增量（正文/思考） |
| `permission` / `permission.resolved` | 弹审批卡 / 撤审批卡 |
| `prompt.echo` | 本地回显用户消息 |
| `error` | 后端错误文案 |

## 快速开始

前提：装好 `crush`，并以 TCP 方式启动 server（默认是 unix socket，网页连不上）。

```bash
# 1. crush server
crush server -H tcp://127.0.0.1:18730
curl -s http://127.0.0.1:18730/v1/health   # 期望 200

# 2. 构建 ccrush（Go 1.24+）
go build -o ccrush .
# 离线环境：GOPROXY=off GOMODCACHE=/path/to/gomodcache go build -o ccrush .

# 3. 运行
./ccrush -bind 127.0.0.1:8090 \
         -crush-url http://127.0.0.1:18730 \
         -web ./web
```

浏览器打开 `http://127.0.0.1:8090/`，首次进入用密码登录：

- 密码默认在 `~/.config/ccrush/state.json` 的 `password` 字段（首次启动随机生成）；
- `POST /api/auth/login {"password":"..."}` 换 token，token 只存在内存里，**进程重启后需重新登录**。

工作区必须在 crush 里先挂载过（在某个项目目录跑一次 `crush` TUI 即可），否则列表为空。

## 启动参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `-bind` | `127.0.0.1:8090` | 监听地址；给手机用改成 LAN IP，如 `172.16.130.54:8090` |
| `-crush-url` | `http://127.0.0.1:18730` | crush server 地址 |
| `-web` | `./web` | 前端静态包目录 |
| `-data` | `~/.config/ccrush` | 状态目录（`state.json`） |
| `-no-auth` | `false` | 关闭密码认证（仅建议本机回环使用） |
| `-workspace` | 空 | 首选工作区路径；留空则用上次用过的，再退到第一个非 `/tmp` 工作区 |

环境变量：

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `CCRUSH_PERM_TIMEOUT` | `600s` | 审批卡等待上限，超时自动拒绝（Go duration 语法） |

`state.json` 里持久化：`password`、`workspace_path`、`selected_provider`/`selected_model`、`permission_mode`、`hidden_workspaces`。

## 关键设计

### 工作区以 path 为锚，不缓存 id

crush server 每次重启都会按目录重新生成 workspace id，同一个目录 id 全变。任何"记住 id"的缓存重启后都会 404（会话和消息其实都还在）。所以 `state.json` 只记 path，每次用时在 server 列表里按 path 找回最新 id；path 找不到才回落到列表第一个。

### 常驻订阅事件流

crush 的 `/v1/.../events` SSE 是"有客户端连着才推送"的。早期版本只在有人打开会话页时才订阅，后果是没人看页面时 `permission_request` 直接丢——agent 干等，审批卡时有时无。现在 `hub.loopSubscribe()` 在后台每 15 秒确保当前工作区已订阅（`subscribeSSE` 按 wsID 幂等），wsID 变了就重新订阅。

## 审批策略

统一策略，ccrush 与同作者的 [crush-web](https://github.com/redbrotherchen/crush-web) 保持同一口径：

| 场景 | 行为 |
| --- | --- |
| `write` / `edit` / `multiedit`，无 danger 标记，且路径在工作目录内 | 后台直接 `allow_session`，**不弹卡** |
| 工作目录外的写、`bash` 等命令 | 正常弹卡 |
| 用户点「允许」 | 发 `allow_session`（会话级持久授权），同类请求本会话不再逐条问 |
| 600 秒无人处理 | 自动 `deny`，agent 收到 `User denied permission`，自行决定终止或换工具；同时撤卡。crush 服务端**没有**自己的审批超时，不处理就永远挂着，超时完全由 ccrush 的定时器决定 |
| 任意客户端已处理 | `permission_notification` → 广播 `permission.resolved`，所有端同时撤卡，不再堆僵尸卡；随后按服务端真实忙闲纠偏 |
| 运行结束（`run_complete`） | 清空该会话全部待审批项。**它是唯一的终态来源**：超时与审批路径都不自己推「已完成」，避免横幅说完成、工具其实还在跑 |

`bash` 故意不做目录自动放行：它带的 `Path` 只是 cwd，放行等于放行任意命令。

## 大模型设置

设置抽屉第五项「大模型」：一条 provider = 一个 **Base URL + API Key + 模型清单**，与 [crush-web](https://github.com/redbrotherchen/crush-web) 的口径一致（provider 数组整体替换）。

| 能力 | 接口 | 说明 |
| --- | --- | --- |
| 读配置 | `GET /api/settings` | 直读 `providers` 表，密钥只回 `api_key_set` / `api_key_masked`（尾四位） |
| 保存 | `PUT /api/settings` | 带 `providers[]` 才动配置；只带 `selected` / `permission_mode` 的请求不会误清空。返回保存后的全量设置 |
| 拉模型目录 | `POST /api/settings/models` | 入参 `{provider_id}` 或一组临时参数（表单还没保存也能拉）；返回 `{models, endpoint, status, attempts}` |
| 验证模型 | `POST /api/settings/verify` | 入参 `{provider_id, model}`，按协议发一次 `max_tokens=1` 的对话请求 |

### 为什么写全局配置

provider 一律写 **`ScopeGlobal`**（`~/.local/share/crush/crush.json`）：用户期望"改一次所有工作区都生效"，而 `ScopeWorkspace` 落到项目内 `.crush/crush.json`，只有那一个目录看得到。

写盘顺序固定：先 `providers.<id>.{name,base_url,type,discover_models,models}`（按 key 排序），再 `config/provider-key` 写密钥，最后 `agent/update` 让 coordinator 重建模型实例。密钥必须后写——`config/provider-key` 只认已存在的 id，新 id 先调它是 500 `not found in known providers`。

> **`crushrc` 会覆盖手改的配置**：`~/.config/crush/crushrc` 在每次 `crush server` 启动时执行 `provider add` / `model add`，所以设置页里的改动在**当前进程内**生效，server 重启后会被 crushrc 重新断言一遍。想让改动长期有效，要同步改 crushrc 或删掉其中对应的 `provider add`。

### 协议：completions / messages / responses

crush 支持三种线上协议（ccweb 的 claude CLI 只有 Messages，所以那边没有这一项）：

| 值 | 端点 | 密钥头 |
| --- | --- | --- |
| `completions`（默认） | `{base}/chat/completions` | `Authorization: Bearer` |
| `messages` | `{base}/v1/messages` | `x-api-key`；密钥以 `Bearer ` 开头时改走 `Authorization` |
| `responses` | `{base}/responses` | `Authorization: Bearer` |

DeepSeek / 千问 / 各类中转选 `completions`；只有端点明确写着 Anthropic 兼容才选 `messages`。选错的表现是对话**整场 404**。界面上协议与认证方式联动：切到 OpenAI 兼容协议会把认证方式一并改成 Bearer。

两层容易踩的坑：

- **没有模型的 provider 会被 crush 静默丢弃**（`load.go`: "Skipping custom provider because the provider has no models"），所以保存时直接拒绝零模型的 provider，而不是假装成功。
- **`discover_models` 恒写 `false`**：否则 crush 会把网关的完整模型目录塞进模型菜单，和用户挑好的清单混在一起。

### 输入框下方的模型切换

聊天输入框下方的模型菜单（`ModelMenu`）读的就是 `GET /api/settings` 的 `providers[].models` + `model_meta`。切换分两种：

- **新对话页**：写全局 `selected`，下一次新建按它起
- **已有对话**：只改这一条（`PATCH /api/conversations`）；同提供商的热切换发 `{kind:"model", model}`，跨提供商或容量/档位变了则按同一 id 重开

## 移动端适配

适配层单独一份 `web/assets/mobile.css`，只在 `max-width: 640px` 或 `pointer: coarse` 下生效，桌面三栏几何完全不动。

> 为什么单独一个文件：前端打包产物是 `index-<hash>.css`，服务端对 `/assets/*` 下发 `Cache-Control: public, max-age=31536000, immutable`，原地改内容浏览器永远不会重拉。必须新文件名 + `?v=` 版本号（`index.html` 里引用 `mobile.css?v=...`）。

| 位置 | 规则 | 目的 |
| --- | --- | --- |
| 顶栏图标按钮 | 29–30px → 44×44px | 手指点得准 |
| 消息气泡操作按钮 | 28px → 40px | 同上 |
| 侧栏行内按钮 | → 36px | 不撑高列表行 |
| 10px 状态小字 | → 12px | 可读 |
| 授权卡按钮（允许/拒绝） | 29px → 40px 高、13px 字 | 手机点得准、看得清 |
| 授权卡命令块 | 横向滚动 → 自动折行 | 右侧内容不再被裁掉 |
| 输入框 `.composer-textarea` | min-height 44px、字号 ≥16px | 够高；iOS 聚焦不自动放大 |
| `.composer-card` | `env(safe-area-inset-bottom)` | 避开刘海屏手势条 |
| 表格 | `table-layout: auto` | 不被压成逐字断行 |
| 触控元素 | `touch-action: manipulation` | 去掉 300ms 双击缩放等待 |

## systemd（用户级）

```ini
[Unit]
Description=ccrush
After=crush-server.service

[Service]
Type=simple
ExecStart=%h/ccrush/ccrush -bind 172.16.130.54:8090 -web %h/ccrush/web -crush-url http://127.0.0.1:18730
Restart=always
RestartSec=3

[Install]
WantedBy=default.target
```

改了 `-bind` 后注意防火墙/网段，别把没有认证的实例暴露到公网。

## 已知限制

- crush 的 `/permissions/skip` 端点不存在（服务端 404），ccrush 读取权限模式时会报错；不影响审批功能，前端按默认值处理。
- 前端源码的唯一权威位置是本仓库的 `frontend/`；`src/claudecode-webui/frontend` 是历史来源，已归档不再引用。改前端后执行 `cd frontend && ./build.sh`（需先 `npm install`），它会把产物同步到 `web/`。移动端适配层仍单独一份 `web/assets/mobile.css` + `index.html` 的 `?v=` 引入行，替换 `web/` 时要一起带上。
- 设置页写 provider 走全局配置（`ScopeGlobal`），但 `~/.config/crush/crushrc` 会在每次 `crush server` 启动时重新 `provider add` / `model add`，覆盖同名 provider 的手改结果。见「大模型设置」。
- 只实现 ccweb 契约的一个子集，未实现的端点统一返回 501（`/api/attachments`、`/api/fs/download` 等）。
- token 存内存：重启进程 = 所有客户端需重新登录。
