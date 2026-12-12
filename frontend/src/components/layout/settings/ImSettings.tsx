// 「设置 → IM消息」：把外部 IM 渠道接进 ccrush，让消息变成对话。
//
// ## 这一页现在是什么、不是什么
//
// 它**保存渠道凭据**并把它们交回后端，**但入站链路还没接通**：后端目前没有任何
// IM 端点（`/api/im/*` 一个也不存在），所以渠道配好之后不会真的收到消息。页首
// 那条提示必须留着——否则用户配完以为能用了，排查起来毫无头绪。
//
// 这条链路的目标形态（goim 桥接方案，见 im-proto 的六个渠道实现）：
//   IM 平台 → 回调/长轮询 → goim 归一化成 Inbound → ccrush 建会话/追加一轮
// 六个渠道的协议都是**纯 HTTP + JSON/XML + 标准库算得出的签名**，不需要厂商 SDK。
//
// ## 凭据放在哪
//
// **绝不进 `crushrc`**：那份文件是 crush 的工作区配置，会被读进模型上下文。
// 页面上明确写出这一点，避免后来的人图省事把 secret 塞进去。
//
// ## 六个渠道的差异是真实的，不要为了整齐而抹平
//
// 每个渠道要的字段、能不能主动发消息、有没有配额，都不一样。尤其微信个人号
// （ilink）：Bearer token 不会过期，但 context_token 24 小时过期（由入站消息
// 刷新），另有「每 token 每 24 小时 10 条主动消息」的配额，且 claw 同时只能绑
// 一个 agent——这三件事互相独立，必须分别写清楚，不能让用户以为「配好就能随便发」。

import { useEffect, useRef, useState } from "react";
import { useT } from "../../../lib/i18n";
import { useImStore } from "../../../store/useImStore";
import type { ImRuntimePayload } from "../../../transport/security";
import { apiFetch } from "../../../lib/runtime";
import { Button } from "../../common/Button";
import { IconAlert } from "../../common/Icons";
import { Section, SettingRow, SettingRows } from "./Section";

/**
 * 渠道清单。字段名与 `im-proto/<渠道>` 的 `Config` 一一对应，
 * 改动时两边一起改（那边是唯一实现）。
 */
type ChannelKey = "feishu" | "dingtalk" | "wecom" | "qqbot" | "weixin" | "webhook";

type Field = {
  /** 与后端 Config 的字段同名（驼峰），保存时原样传。 */
  key: string;
  labelZh: string;
  labelEn: string;
  /** 密钥类字段：输入框掩码显示，回填时不回真值。 */
  secret?: boolean;
  hintZh?: string;
  hintEn?: string;
};

type Channel = {
  key: ChannelKey;
  nameZh: string;
  nameEn: string;
  /** 这个渠道的特色限制。有就显示成一行 warn 提示。 */
  noteZh?: string;
  noteEn?: string;
  fields: Field[];
};

const CHANNELS: Channel[] = [
  {
    key: "feishu",
    nameZh: "飞书",
    nameEn: "Feishu / Lark",
    fields: [
      { key: "appId", labelZh: "App ID", labelEn: "App ID" },
      {
        key: "appSecret",
        labelZh: "App Secret",
        labelEn: "App Secret",
        secret: true,
      },
      {
        key: "encryptKey",
        labelZh: "Encrypt Key",
        labelEn: "Encrypt Key",
        secret: true,
        hintZh: "开放平台「事件订阅」里配置；留空表示不加密。",
        hintEn: "Set in Event Subscriptions; empty means unencrypted.",
      },
      {
        key: "verificationToken",
        labelZh: "Verification Token",
        labelEn: "Verification Token",
        secret: true,
        hintZh: "用于校验回调来源。",
        hintEn: "Used to verify the callback origin.",
      },
    ],
  },
  {
    key: "dingtalk",
    nameZh: "钉钉",
    nameEn: "DingTalk",
    fields: [
      {
        key: "clientId",
        labelZh: "Client ID（App Key）",
        labelEn: "Client ID (App Key)",
        hintZh: "企业内部机器人的 App Key，Stream Mode 凭据。",
        hintEn: "Internal robot App Key, used by Stream Mode.",
      },
      {
        key: "clientSecret",
        labelZh: "Client Secret（App Secret）",
        labelEn: "Client Secret (App Secret)",
        secret: true,
        hintZh: "企业内部机器人的 App Secret，不会显示在界面上。",
        hintEn: "Internal robot App Secret; never shown in the UI.",
      },
    ],
    noteZh: "走 Stream Mode（WebSocket 长连）收发消息，无需配置回调地址。",
    noteEn: "Uses Stream Mode (WebSocket); no callback URL needed.",
  },
  {
    key: "wecom",
    nameZh: "企业微信",
    nameEn: "WeCom",
    fields: [
      { key: "corpId", labelZh: "Corp ID", labelEn: "Corp ID" },
      { key: "token", labelZh: "Token", labelEn: "Token", secret: true },
      {
        key: "encodingAesKey",
        labelZh: "EncodingAESKey",
        labelEn: "EncodingAESKey",
        secret: true,
        hintZh: "43 字符，不含补位的「=」。",
        hintEn: "43 characters, without the trailing “=”.",
      },
    ],
  },
  {
    key: "qqbot",
    nameZh: "QQ 机器人",
    nameEn: "QQ Bot",
    fields: [
      { key: "appId", labelZh: "App ID", labelEn: "App ID" },
      { key: "appSecret", labelZh: "App Secret", labelEn: "App Secret", secret: true },
    ],
    noteZh: "走官方 QQ 开放平台，与个人 QQ 账号无关。",
    noteEn: "Uses the official QQ open platform, not a personal QQ account.",
  },
  {
    key: "weixin",
    nameZh: "微信个人号（ilink）",
    nameEn: "Personal WeChat (ilink)",
    fields: [
      {
        key: "token",
        labelZh: "Bearer Token",
        labelEn: "Bearer Token",
        secret: true,
        hintZh: "ilink bot 的鉴权 token，不会过期，配好长期有效。",
        hintEn: "The ilink bot auth token. It does not expire.",
      },
      {
        key: "baseUrl",
        labelZh: "Base URL",
        labelEn: "Base URL",
        hintZh: "留空用官方地址，便于指向自建代理。",
        hintEn: "Leave empty for the official endpoint, or point at your own proxy.",
      },
    ],
    noteZh:
      "Bearer token 不会过期，会过期的是 context_token：它由对方发来的消息刷新，超过 24 小时没人说话就失效，得等对方再发一条。另外每个 token 每 24 小时只能主动发 10 条（回复用户不占配额），且 claw 同一时间只能绑一个 agent——绑了新的会把旧的踢下线。",
    noteEn:
      "The Bearer token never expires; the context_token does — it refreshes on each inbound message and lapses after 24 hours of silence. Each token also allows only 10 proactive messages per 24 hours (replies don't count), and a claw can bind only one agent at a time — connecting another evicts the previous one.",
  },
  {
    key: "webhook",
    nameZh: "通用 Webhook",
    nameEn: "Generic webhook",
    fields: [
      {
        key: "secret",
        labelZh: "签名密钥",
        labelEn: "Signing secret",
        secret: true,
        hintZh: "HMAC-SHA256 校验；留空则只靠 Header Token。",
        hintEn: "HMAC-SHA256 verification; empty means Header Token only.",
      },
      {
        key: "headerToken",
        labelZh: "Header Token",
        labelEn: "Header Token",
        secret: true,
        hintZh: "Bearer 风格令牌；留空则不校验（不推荐）。",
        hintEn: "Bearer-style token; empty disables verification (not recommended).",
      },
    ],
    noteZh: "给自建服务用：任何能发 HTTP 请求的东西都能把消息送进来。",
    noteEn: "For your own services: anything that can send an HTTP request can deliver a message.",
  },
];

/**
 * 桥接运行状态卡。
 *
 * 三个信息按重要性排：
 *   1. 跑没跑（决定「现在发消息有没有人接」）；
 *   2. 每个已启用渠道能不能把回复发出去（reply_ready）；
 *   3. 出了问题是什么问题（配置不全 / 发送失败）。
 *
 * 刻意不显示 peer id 与凭据：这一屏可能被截图贴给别人看。
 */
function RuntimeCard({
  runtime,
  toggling,
  onToggle,
  onRefresh,
}: {
  runtime: ImRuntimePayload | null;
  toggling: boolean;
  onToggle: (on: boolean) => Promise<boolean>;
  onRefresh: () => Promise<void>;
}) {
  const t = useT();
  const running = runtime?.running ?? false;
  // Array.isArray 而不是 `?? []`：这一页和二进制是分别升级的（前端在 web/ 快照里），
  // 版本错配时后端可能返回意料之外的结构。宁可把渠道列表当成空，也不能让整个
  // 设置页白屏——用户还要用这一页去修配置。
  const list = Array.isArray(runtime?.channels) ? runtime.channels : [];
  const active = list.filter((c) => c?.active);
  const broken = list.filter((c) => !c?.active);
  // 「跑起来了但一个渠道都没在用」是空转，值得单独提示。
  const idle = running && active.length === 0;

  return (
    <div className="rounded-lg border border-line">
      <div className="flex items-center justify-between gap-3 border-b border-line px-3 py-2.5">
        <div className="flex min-w-0 items-center gap-2">
          <span
            className={`inline-block h-2 w-2 shrink-0 rounded-full ${
              running ? "bg-ok" : "bg-ink-2/40"
            }`}
            aria-hidden
          />
          <span className="text-[12.5px] font-medium text-ink-1">
            {running
              ? t("消息桥运行中", "Message bridge running")
              : t("消息桥未运行", "Message bridge stopped")}
          </span>
          {running && active.length > 0 && (
            <span className="truncate text-[11px] text-ink-2">
              {t(
                `${active.length} 个渠道 · ${runtime?.pending ?? 0} 条在等回复`,
                `${active.length} channel(s) · ${runtime?.pending ?? 0} awaiting reply`,
              )}
            </span>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <Button variant="ghost" onClick={() => void onRefresh()} disabled={toggling}>
            {t("刷新", "Refresh")}
          </Button>
          <Button
            variant={running ? "ghost" : "primary"}
            onClick={() => void onToggle(!running)}
            disabled={toggling}
          >
            {toggling
              ? t("处理中…", "Working…")
              : running
                ? t("停止", "Stop")
                : t("启动", "Start")}
          </Button>
        </div>
      </div>

      <div className="space-y-2 px-3 py-2.5">
        {idle && (
          <p className="text-[11.5px] leading-relaxed text-warn">
            {t(
              "已启动但没有任何可用渠道：请先在下面填完一个渠道的凭据。",
              "Started but no channel is usable: fill in one channel's credentials below first.",
            )}
          </p>
        )}

        {active.map((c) => (
          <div key={c.channel} className="flex items-start gap-2 text-[11.5px]">
            <span className="w-20 shrink-0 font-medium text-ink-2">{c.channel}</span>
            <span className="min-w-0 flex-1 text-ink-2">
              {c.reply_ready ? (
                <span className="text-ok">{t("可收可回", "Receive and reply")}</span>
              ) : (
                <span className="text-warn">
                  {t(
                    "只能接收，回复发不出去（该渠道发送尚未实现）",
                    "Receive only — replies cannot be sent (not implemented for this channel)",
                  )}
                </span>
              )}
              {c.last_error && (
                <span className="mt-0.5 block text-danger">{c.last_error}</span>
              )}
            </span>
          </div>
        ))}

        {broken.map((c) => (
          <div key={c.channel} className="flex items-start gap-2 text-[11.5px]">
            <span className="w-20 shrink-0 font-medium text-ink-2">{c.channel}</span>
            <span className="min-w-0 flex-1 text-danger">
              {c.error ?? t("配置不完整", "Incomplete configuration")}
            </span>
          </div>
        ))}

        {runtime?.path && (
          <p className="pt-0.5 font-mono text-[10.5px] break-all text-ink-2">
            {t("会话映射", "Session map")}: {runtime.path}
          </p>
        )}
      </div>
    </div>
  );
}

/**
 * 微信扫码绑定：申请登录二维码 → 长轮询状态 → confirmed 时把 bot_token 回填到 token 字段。
 * 二维码 PNG 由后端生成（base64），前端直接 <img>，不需要二维码库。
 */
function WeixinQrBind({ onToken, onBaseUrl }: { onToken: (token: string) => void; onBaseUrl?: (u: string) => void }) {
  const t = useT();
  const [qr, setQr] = useState<{ id: string; png: string; url: string } | null>(null);
  const [status, setStatus] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const alive = useRef(true);
  useEffect(() => () => { alive.current = false; }, []);

  const poll = async (id: string) => {
    // scaned_but_redirect：网关把会话挪到用户所属 IDC，后续轮询必须换主机继续问，
    // 否则永远停在 wait——这是旧版「扫了码也一直不确认」的根因之一。
    let host = "";
    for (;;) {
      if (!alive.current) return;
      let d: {
        status?: string; bot_token?: string; baseurl?: string; redirect_host?: string;
      } | null = null;
      try {
        d = await apiFetch<{
          status?: string; bot_token?: string; baseurl?: string; redirect_host?: string;
        }>(
          `/api/im/weixin/qr/poll?qrcode=${encodeURIComponent(id)}` +
            (host ? `&host=${encodeURIComponent(host)}` : ""),
          { timeoutMs: 40_000 },
        );
      } catch {
        // 长轮询超时或网络抖动：稍等再试，用户取消后用 alive 退出。
        await new Promise((r) => setTimeout(r, 1500));
        continue;
      }
      if (!alive.current) return;
      setStatus(d.status ?? "");
      if (d.redirect_host) host = d.redirect_host;
      if (d.status === "confirmed" || d.status === "binded_redirect") {
        if (d.bot_token) {
          // 服务端下发的 bot_token 本身就是 `accountId@im.bot:secret` 复合串
          // （对照官方 openclaw-weixin 与 DSH dsh-im-connect 实测），直接当 Bearer 用。
          // 旧版在这里又拼了一层 ilink_bot_id 前缀，造成 accountId 重复、认证 -14——
          // 「扫码后一直绑不上」的头号根因。后端协议层也有兜底归一化，别再拼回去。
          onToken(d.bot_token);
        }
        // baseurl 是该 bot 绑定的 IDC 网关地址，必须一起回填；用默认 ilinkai 连不上就
        // 表现为「clawbot 没上线 / 无法连接」。
        if (d.baseurl && onBaseUrl) onBaseUrl(d.baseurl);
        setQr(null);
        setStatus("");
        return;
      }
      if (d.status === "expired") {
        setQr(null);
        setErr(t("二维码已过期，请重新生成。", "QR code expired, please regenerate."));
        return;
      }
      if (d.status === "verify_code_blocked") {
        setQr(null);
        setErr(t("验证码错误次数过多，本次绑定被中止，请重新扫码。", "Too many wrong verification codes; binding aborted. Scan again."));
        return;
      }
      // wait / scaned / scaned_but_redirect / need_verifycode … 继续轮询
    }
  };

  const start = async () => {
    setBusy(true);
    setErr(null);
    setStatus("");
    try {
      const d = await apiFetch<{ qrcode: string; qrcode_png_base64?: string; qrcode_url?: string }>(
        "/api/im/weixin/qr/start",
        { method: "POST", timeoutMs: 15_000 },
      );
      setQr({ id: d.qrcode, png: d.qrcode_png_base64 ?? "", url: d.qrcode_url ?? "" });
      void poll(d.qrcode);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  if (!qr) {
    return (
      <div className="flex items-center gap-2">
        <Button size="sm" variant="secondary" disabled={busy} onClick={() => void start()}>
          {busy ? t("正在获取二维码…", "Fetching QR…") : t("扫码绑定微信", "Scan to bind")}
        </Button>
        {err && <span className="text-[11px] text-danger">{err}</span>}
      </div>
    );
  }
  return (
    <div className="flex flex-col items-center gap-2 rounded-lg border border-line bg-panel p-3">
      {qr.png ? (
        <img
          src={`data:image/png;base64,${qr.png}`}
          alt={t("微信登录二维码", "WeChat login QR")}
          className="h-[220px] w-[220px] rounded bg-white p-1"
        />
      ) : (
        <span className="break-all text-[11px] text-muted">{qr.url}</span>
      )}
      <span className="text-[11px] text-muted">
        {status === "scaned"
          ? t("已扫码，请在手机上确认", "Scanned — confirm on your phone")
          : t("请用微信扫描二维码", "Scan with WeChat")}
      </span>
      <Button
        size="sm"
        variant="ghost"
        onClick={() => {
          setQr(null);
          setStatus("");
        }}
      >
        {t("取消", "Cancel")}
      </Button>
    </div>
  );
}

export function ImSettings() {
  const t = useT();
  /** 当前展开配置的渠道（同一时刻只展开一个，六个全展开会有几十个输入框）。 */
  const [openKey, setOpenKey] = useState<ChannelKey | null>(null);

  const saved = useImStore((s) => s.saved);
  const path = useImStore((s) => s.path);
  const drafts = useImStore((s) => s.drafts);
  const loading = useImStore((s) => s.loading);
  const saving = useImStore((s) => s.saving);
  const error = useImStore((s) => s.error);
  const load = useImStore((s) => s.load);
  const openChannel = useImStore((s) => s.openChannel);
  const setField = useImStore((s) => s.setField);
  const saveChannel = useImStore((s) => s.saveChannel);
  const dirty = useImStore((s) => s.dirty);
  const runtime = useImStore((s) => s.runtime);
  const toggling = useImStore((s) => s.toggling);
  const loadRuntime = useImStore((s) => s.loadRuntime);
  const toggleBridge = useImStore((s) => s.toggleBridge);

  useEffect(() => {
    void load();
    // 运行状态与凭据一起读：用户打开这一页最想知道的首先是「它现在跑没跑」。
    void loadRuntime();
  }, [load, loadRuntime]);

  /** 展开/收起。展开时把已保存的掩码铺进草稿（openChannel 幂等）。 */
  const toggle = (key: ChannelKey) => {
    const next = openKey === key ? null : key;
    setOpenKey(next);
    if (next) openChannel(next);
  };

  return (
    <div className="mx-auto max-w-2xl space-y-7">
      {/* 读/存失败要直接说出来：凭据没存上而界面看着正常，用户会以为配好了。 */}
      {error && (
        <div className="flex items-start gap-2.5 rounded-lg border border-danger/40 bg-danger/8 px-3 py-2.5">
          <IconAlert size={14} className="mt-0.5 shrink-0 text-danger" />
          <p className="text-[11.5px] leading-relaxed text-ink-2">{error}</p>
        </div>
      )}

      {/* 运行状态。
          这里刻意把「跑没跑」放在凭据之前：配好凭据却没启动是最常见的困惑，
          界面必须先回答「现在通不通」，再让用户去填细节。 */}
      <RuntimeCard
        runtime={runtime}
        toggling={toggling}
        onToggle={toggleBridge}
        onRefresh={loadRuntime}
      />

      <Section
        title={t("消息渠道", "Message channels")}
        desc={t(
          "把一个 IM 渠道接进来，消息就会变成对话。点开一个渠道填凭据。",
          "Connect an IM channel and its messages become conversations. Open a channel to fill in its credentials.",
        )}
      >
        <div className="space-y-2">
          {CHANNELS.map((ch) => {
            const open = openKey === ch.key;
            return (
              <div key={ch.key} className="rounded-lg border border-line">
                <button
                  type="button"
                  onClick={() => toggle(ch.key)}
                  aria-expanded={open}
                  className="flex w-full items-center gap-2 px-3 py-2.5 text-left"
                >
                  <span className="min-w-0 flex-1">
                    <span className="block text-[12.5px] font-medium text-ink">{t(ch.nameZh, ch.nameEn)}</span>
                  </span>
                  {saved?.[ch.key] && Object.keys(saved[ch.key] ?? {}).length > 0 && (
                    <span className="shrink-0 rounded-full bg-ok/12 px-1.5 py-0.5 text-[10px] text-ok">
                      {t("已配置", "Configured")}
                    </span>
                  )}
                  <span className="shrink-0 text-[11px] text-muted">
                    {t(open ? "收起" : "配置", open ? "Collapse" : "Configure")}
                  </span>
                </button>
                {open && (
                  <div className="border-t border-line px-3 pb-3">
                    {ch.noteZh && (
                      <p className="mt-2.5 rounded-md bg-warn/8 px-2.5 py-2 text-[11px] leading-relaxed text-ink-2">
                        {t(ch.noteZh, ch.noteEn ?? ch.noteZh)}
                      </p>
                    )}
                    <SettingRows>
                      {ch.fields.map((f) => (
                        <SettingRow
                          key={f.key}
                          title={t(f.labelZh, f.labelEn)}
                          desc={f.hintZh ? t(f.hintZh, f.hintEn ?? f.hintZh) : undefined}
                          stacked
                        >
                          <input
                            type={f.secret ? "password" : "text"}
                            autoComplete="off"
                            // 凭据不进浏览器的自动填充（见 lib/autofill 的同一理由）。
                            data-form-type="other"
                            placeholder={t("未配置", "Not set")}
                            value={drafts[ch.key]?.[f.key] ?? ""}
                            onChange={(e) => setField(ch.key, f.key, e.target.value)}
                            className="w-full rounded-md border border-line bg-panel px-2.5 py-1.5 font-mono text-[12px] text-ink outline-none focus:border-brand"
                          />
                        </SettingRow>
                      ))}
                      {ch.key === "weixin" && (
                        <SettingRow
                          title={t("扫码绑定", "Scan to bind")}
                          desc={t(
                            "用手机微信扫码，确认后自动获取并填入上面的 Bearer Token（无需手动粘贴）。",
                            "Scan with WeChat; the Bearer Token is fetched and filled automatically.",
                          )}
                          stacked
                        >
                          <WeixinQrBind onToken={(tok) => setField("weixin", "token", tok)} onBaseUrl={(u) => setField("weixin", "baseUrl", u)} />
                        </SettingRow>
                      )}
                    </SettingRows>
                    <div className="mt-3 flex items-center justify-end gap-2">
                      {dirty(ch.key) && (
                        <span className="text-[11px] text-muted">{t("有未保存的改动", "Unsaved changes")}</span>
                      )}
                      <Button
                        size="sm"
                        variant="secondary"
                        disabled={!dirty(ch.key) || saving}
                        onClick={() => void saveChannel(ch.key)}
                      >
                        {saving ? t("保存中…", "Saving…") : t("保存", "Save")}
                      </Button>
                    </div>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </Section>

      <Section
        title={t("凭据存放", "Where credentials live")}
        desc={t(
          "密钥只存在应用配置目录，不进 crushrc。",
          "Secrets stay in the app config directory, never in crushrc.",
        )}
      >
        <p className="text-[11.5px] leading-relaxed text-ink-2">
          {t(
            "crushrc 是工作区配置文件、会被读进模型上下文，所以凭据绝不写在那里。渠道密钥单独存放在 .security.json（权限 0600），页面只显示掩码、不回填真值。",
            "crushrc is a workspace config file that gets read into the model context, so credentials are never written there. Channel secrets live in .security.json (mode 0600); this page only shows masked values and never echoes the real ones.",
          )}
        </p>
        {loading && (
          <p className="mt-2 text-[11px] text-muted">{t("正在读取…", "Loading…")}</p>
        )}
        {path && (
          <p className="mt-2 break-all font-mono text-[11px] text-muted">{path}</p>
        )}
      </Section>
    </div>
  );
}
