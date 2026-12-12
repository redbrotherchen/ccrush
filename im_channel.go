// IM 渠道的统一适配层。
//
// 把六个渠道各不相同的「怎么收、怎么发」收敛成两个接口（Inbound / Outbound），
// im_bridge.go 只跟接口打交道。这样加一个渠道 = 加一个实现，不用动桥接逻辑。
//
// 【现实约束：不是每个渠道都能出站】
// 目前只有 weixin / qqbot / webhook 有发送实现；feishu / wecom 的发送还没写，
// dingtalk 的 SendText 是**群机器人** webhook（需要另配 access_token，跟入站
// handler 用的 appKey 不是一回事）。所以：
//   - CanReply() 返回 false 的渠道，桥接层照常接收、照常跑 agent，但回复发不
//     出去，只写日志。**这不是静默失败**——状态接口会报 reply_ready=false，
//     前端能显示「只能收不能回」。
//   - 不假装支持：宁可在界面上说没配好，也不要让用户发完消息等一个永远不来的回复。
package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"improto/dingtalk"
	"improto/feishu"
	"improto/qqbot"
	"improto/webhook"
	"improto/wecom"
	"improto/weixin"
)

// imInbound 是一条已经归一化的入站消息。
type imInbound struct {
	// Channel 是渠道名（feishu/dingtalk/...），小写。
	Channel string
	// Peer 是该渠道里的对端标识（open_id / staffId / fromUserName / ...）。
	Peer string
	// Text 是正文。
	Text string
	// MsgID 用于幂等去重，可空。
	MsgID string
}

// imOutbound 是出站能力。
type imOutbound interface {
	// Send 发一条文本给 peer。
	Send(ctx context.Context, peer, text string) error
}

// imChannel 是一个渠道的完整能力。
type imChannel interface {
	// Name 返回渠道名（小写）。
	Name() string
	// Handler 返回处理该渠道回调的 HTTP handler；入站消息交给 onIn。
	Handler(onIn func(imInbound)) http.HandlerFunc
	// Outbound 返回出站实现；返回 nil 表示该渠道只能收不能回。
	Outbound() imOutbound
}

// imChannelConfig 是构造渠道所需的原始配置（来自 .security.json 的扁平键值）。
type imChannelConfig map[string]string

// get 读一个字段，去空白。
func (c imChannelConfig) get(key string) string {
	return strings.TrimSpace(c[key])
}

// missing 返回缺失的必填字段（相对 need 列表）。
func (c imChannelConfig) missing(need []string) []string {
	var out []string
	for _, k := range need {
		if c.get(k) == "" {
			out = append(out, k)
		}
	}
	return out
}

// buildIMChannel 按渠道名构造适配器。
//
// 配置不全时返回 error，调用方据此把该渠道标为「未配置」而不是崩掉——
// 用户可能只配了飞书，没配钉钉，这是正常状态。
func buildIMChannel(name string, cfg imChannelConfig, hc *http.Client, dataDir string) (imChannel, error) {
	switch strings.ToLower(name) {
	case "feishu":
		need := []string{"appId", "appSecret", "verificationToken"}
		if m := cfg.missing(need); len(m) > 0 {
			return nil, fmt.Errorf("feishu 缺少配置：%s", strings.Join(m, ", "))
		}
		return &feishuChannel{cfg: feishu.Config{
			AppID:             cfg.get("appId"),
			AppSecret:         cfg.get("appSecret"),
			EncryptKey:        cfg.get("encryptKey"),
			VerificationToken: cfg.get("verificationToken"),
		}, hc: hc}, nil

	case "dingtalk":
		// Stream Mode 凭据沿用 picoclaw 的字段名 clientId/clientSecret；
		// 同时兼容早期只填了 appKey/appSecret 的配置（它们本来就是同一对值）。
		clientID := cfg.get("clientId")
		if clientID == "" {
			clientID = cfg.get("appKey")
		}
		clientSecret := cfg.get("clientSecret")
		if clientSecret == "" {
			clientSecret = cfg.get("appSecret")
		}
		if clientID == "" || clientSecret == "" {
			return nil, fmt.Errorf("dingtalk 缺少配置：clientId / clientSecret（或 appKey / appSecret）")
		}
		return &dingtalkChannel{cfg: dingtalk.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			AppKey:       cfg.get("appKey"),
			AppSecret:    cfg.get("appSecret"),
			RobotCode:    cfg.get("robotCode"),
		}, webhooks: dingtalk.NewSessionWebhookStore(), hc: hc}, nil

	case "wecom":
		need := []string{"corpId", "token", "encodingAesKey"}
		if m := cfg.missing(need); len(m) > 0 {
			return nil, fmt.Errorf("wecom 缺少配置：%s", strings.Join(m, ", "))
		}
		return &wecomChannel{cfg: wecom.Config{
			CorpID:         cfg.get("corpId"),
			Token:          cfg.get("token"),
			EncodingAESKey: cfg.get("encodingAesKey"),
		}, hc: hc}, nil

	case "qqbot":
		need := []string{"appId", "appSecret"}
		if m := cfg.missing(need); len(m) > 0 {
			return nil, fmt.Errorf("qqbot 缺少配置：%s", strings.Join(m, ", "))
		}
		return &qqbotChannel{cfg: qqbot.Config{
			AppID:     cfg.get("appId"),
			AppSecret: cfg.get("appSecret"),
		}, hc: hc}, nil

	case "weixin":
		if cfg.get("token") == "" {
			return nil, fmt.Errorf("weixin 缺少配置：token")
		}
		// context_token 必须落盘：只放内存的话，重启或改配置触发 reload 就丢，
		// 表现为「刚收到消息却回不出去，报缺少 context_token」。
		tokenPath := ""
		if dataDir != "" {
			tokenPath = dataDir + "/.weixin-context-tokens.json"
		}
		ch := &weixinChannel{
			cfg: weixin.Config{
				// 旧版扫码曾在 bot_token 前多拼一层 ilink_bot_id，存下
				// `id:id@im.bot:secret` 或 `id@im.bot:id@im.bot:secret` 这类脏值，
				// 认证一律 -14。这里兜底归一化，老配置无需重扫即可自愈。
				Token:    weixin.NormalizeBotToken(cfg.get("token")),
				BaseURL:  cfg.get("baseUrl"),
				Contexts: weixin.NewContextStoreAt(tokenPath),
			},
			hc: hc,
		}
		return ch, nil

	case "webhook":
		if cfg.get("secret") == "" {
			return nil, fmt.Errorf("webhook 缺少配置：secret")
		}
		url := cfg.get("url")
		return &webhookChannel{cfg: webhook.Config{Secret: cfg.get("secret")}, url: url, hc: hc}, nil

	default:
		return nil, fmt.Errorf("未知渠道：%s", name)
	}
}

// ---- feishu ----

type feishuChannel struct {
	cfg feishu.Config
	hc  *http.Client
}

func (c *feishuChannel) Name() string { return "feishu" }

func (c *feishuChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return feishu.Handler(c.cfg, func(m *feishu.MessageReceive) error {
		peer := m.Sender.SenderID.OpenID
		if peer == "" {
			peer = m.Sender.SenderID.UserID
		}
		if peer == "" {
			peer = m.Sender.SenderID.UnionID
		}
		onIn(imInbound{
			Channel: "feishu",
			Peer:    peer,
			Text:    m.Text(),
			MsgID:   m.Message.MessageID,
		})
		return nil
	})
}

// Outbound 返回 nil：飞书的发送需要 tenant_access_token 换取流程，尚未实现。
func (c *feishuChannel) Outbound() imOutbound { return nil }

// ---- dingtalk ----

type dingtalkChannel struct {
	cfg      dingtalk.Config
	webhooks *dingtalk.SessionWebhookStore
	hc       *http.Client
}

func (c *dingtalkChannel) Name() string { return "dingtalk" }

// Handler 保留早期 HTTP 回调接法（只能收）。Stream Mode 的消息走 ListenLoop，
// 不走 HTTP 回调——钉钉平台推过来的请求也不带我们的 Bearer token。
func (c *dingtalkChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return dingtalk.Handler(c.cfg, func(m *dingtalk.Inbound) error {
		peer := m.SenderStaffID
		if peer == "" {
			peer = m.ConversationID
		}
		onIn(imInbound{
			Channel: "dingtalk",
			Peer:    peer,
			Text:    m.Body(),
			MsgID:   m.MsgID,
		})
		return nil
	})
}

// ListenLoop 用 Stream Mode 连钉钉，把入站消息交给 onIn。
//
// 关键：每条入站消息带来的 SessionWebhook 必须按 chatID 缓存——回复时
// imOutbound.Send 只拿到 peer，拿不到 webhook，只能从缓存里查（picoclaw 同款）。
func (c *dingtalkChannel) ListenLoop(ctx context.Context, onIn func(imInbound)) error {
	return c.cfg.Listen(ctx, func(m *dingtalk.StreamInbound) error {
		// 用 chatID 作 peer（回复 webhook 按会话缓存，不是按人）。
		// 单聊时 chatID 会回退到 sender，见协议层 Listen。
		peer := m.ChatID
		if peer == "" {
			peer = m.SenderID
		}
		c.webhooks.Put(peer, m.SessionWebhook)
		onIn(imInbound{
			Channel: "dingtalk",
			Peer:    peer,
			Text:    m.Text,
			MsgID:   m.MsgID,
		})
		return nil
	})
}

// Outbound 走 Stream Mode 的 session_webhook 回复（能收能回）。
func (c *dingtalkChannel) Outbound() imOutbound {
	return &dingtalkOutbound{webhooks: c.webhooks}
}

type dingtalkOutbound struct{ webhooks *dingtalk.SessionWebhookStore }

func (o *dingtalkOutbound) Send(ctx context.Context, peer, text string) error {
	return dingtalk.Reply(ctx, o.webhooks.Get(peer), text)
}

// ---- wecom ----

type wecomChannel struct {
	cfg wecom.Config
	hc  *http.Client
}

func (c *wecomChannel) Name() string { return "wecom" }

func (c *wecomChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return wecom.Handler(c.cfg, func(m *wecom.Inbound) error {
		onIn(imInbound{
			Channel: "wecom",
			Peer:    m.FromUserName,
			Text:    m.Content,
			MsgID:   m.MsgID,
		})
		return nil
	})
}

// Outbound 返回 nil：企业微信应用消息发送需要 access_token 换取流程，尚未实现。
func (c *wecomChannel) Outbound() imOutbound { return nil }

// ---- qqbot ----

// qqbotChannel 需要 access_token，且 token 会过期，所以自己缓存。
type qqbotChannel struct {
	cfg qqbot.Config
	hc  *http.Client

	// token 被多条路径读：回复发送走这里（ensureToken），监听重连则由
	// cfg.Listen 自己换 token。加锁是为了将来若改成多线程发送也不会踩数据竞争。
	tokenMu  sync.Mutex
	token    string
	tokenExp time.Time
}

func (c *qqbotChannel) Name() string { return "qqbot" }

// Handler 对 QQ 机器人意义有限：官方是 WebSocket 网关推送，不是 HTTP 回调。
// 这里仍返回一个明确报错的 handler，避免路由缺失时静默 404 让人以为配错了。
func (c *qqbotChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "qqbot 使用 WebSocket 网关推送，不接受 HTTP 回调", http.StatusNotImplemented)
	}
}

func (c *qqbotChannel) Outbound() imOutbound { return &qqbotOutbound{ch: c} }

type qqbotOutbound struct{ ch *qqbotChannel }

// ensureToken 取（或刷新）access_token。
func (c *qqbotChannel) ensureToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExp) {
		return c.token, nil
	}
	tok, err := c.cfg.FetchToken(ctx, c.hc)
	if err != nil {
		return "", err
	}
	c.token = tok.AccessToken
	// 提前 60 秒过期，避免边界上刚好失效。
	ttl := time.Duration(tok.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	c.tokenExp = time.Now().Add(ttl - 60*time.Second)
	return c.token, nil
}

func (o *qqbotOutbound) Send(ctx context.Context, peer, text string) error {
	tok, err := o.ch.ensureToken(ctx)
	if err != nil {
		return fmt.Errorf("qqbot 取 token 失败：%w", err)
	}
	// msgID 传空：这是回复消息而不是「主动推送」，不需要被动回复的 msg_id 关联。
	_, err = o.ch.cfg.SendText(ctx, o.ch.hc, tok, peer, text, "")
	return err
}

// ---- weixin ----

type weixinChannel struct {
	cfg weixin.Config
	hc  *http.Client
}

func (c *weixinChannel) Name() string { return "weixin" }

// Handler 对个人微信无意义：它走的是长轮询（Poll），没有 HTTP 回调。
// 保留一个明确报错的 handler，避免路由缺失被误认成配置问题。
func (c *weixinChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "weixin 使用长轮询接收消息，不接受 HTTP 回调", http.StatusNotImplemented)
	}
}

func (c *weixinChannel) Outbound() imOutbound { return &weixinOutbound{ch: c} }

type weixinOutbound struct{ ch *weixinChannel }

func (o *weixinOutbound) Send(ctx context.Context, peer, text string) error {
	_, err := o.ch.cfg.Send(ctx, o.ch.hc, peer, text)
	if err != nil {
		if containsErr(err, weixin.ErrContextTokenExpired) {
			return fmt.Errorf("该对端的 context_token 已过期（24h 内对方没发过消息）")
		}
		if containsErr(err, weixin.ErrQuotaExceeded) {
			return fmt.Errorf("主动消息配额已用尽（每 24h 10 条）")
		}
		if containsErr(err, weixin.ErrMissingContextToken) {
			return fmt.Errorf("缺少 context_token，需等对方先发一条消息")
		}
		return err
	}
	return nil
}

// PollLoop 跑长轮询，把入站消息交给 onIn，直到 ctx 取消。
//
// weixin 的 context_token 由 Poll 内部从入站消息里刷新（cfg.Contexts 非空时），
// 所以回复用的 token 总是最新的——这正是「24h 过期靠对方消息续期」那条规则的落点。
func (c *weixinChannel) PollLoop(ctx context.Context, onIn func(imInbound)) error {
	return c.cfg.Poll(ctx, c.hc, func(m *weixin.Message) error {
		// 自己发的消息不当作入站（群里会回显自己的消息）。
		if strings.TrimSpace(m.Content) == "" {
			return nil
		}
		onIn(imInbound{
			Channel: "weixin",
			Peer:    m.From,
			Text:    m.Content,
			MsgID:   m.MsgID,
		})
		return nil
	})
}

// ListenLoop 连 QQ 网关，把 C2C 私信转成通用入站消息，直到 ctx 取消或断线。
//
// 与 weixin 的差异：微信是 HTTP 长轮询（一问一答式拉取），QQ 是 wss 长连推送。
// 两者最终都归一到 onIn(imInbound)，所以 im_bridge 不用区分渠道——这正是
// imChannel 接口的价值。
//
// 返回 error 表示这条连接断了（服务端关闭 / 心跳超时 / token 失效）。
// 调用方（im_bridge.startPollers）负责退避重连，每次重连都会重新换 token，
// 所以长跑中 token 过期不会让机器人永久掉线。
func (c *qqbotChannel) ListenLoop(ctx context.Context, onIn func(imInbound)) error {
	return c.cfg.Listen(ctx, c.hc, func(m *qqbot.Inbound) error {
		text := qqbot.CleanContent(m.Content)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		peer := m.Sender()
		if peer == "" {
			return nil
		}
		onIn(imInbound{
			Channel: "qqbot",
			Peer:    peer,
			Text:    text,
			MsgID:   m.MsgID,
		})
		return nil
	})
}

// ---- webhook ----

type webhookChannel struct {
	cfg webhook.Config
	url string
	hc  *http.Client
}

func (c *webhookChannel) Name() string { return "webhook" }

func (c *webhookChannel) Handler(onIn func(imInbound)) http.HandlerFunc {
	return webhook.Handler(c.cfg, func(m *webhook.Inbound) error {
		onIn(imInbound{
			Channel: "webhook",
			Peer:    m.Sender,
			Text:    m.Content,
			MsgID:   m.MsgID,
		})
		return nil
	})
}

func (c *webhookChannel) Outbound() imOutbound {
	if c.url == "" {
		return nil
	}
	return &webhookOutbound{url: c.url, secret: c.cfg.Secret, hc: c.hc}
}

type webhookOutbound struct {
	url    string
	secret string
	hc     *http.Client
}

// Send 忽略 peer：webhook 的回复目标是配置里的固定 URL，不是按对端路由的。
// 换句话说 webhook 渠道假定「一个 URL 对应一个下游」，多对端共用一个回调地址。
func (o *webhookOutbound) Send(ctx context.Context, peer, text string) error {
	o2 := webhook.Outbound{URL: o.url, Secret: o.secret, Client: o.hc}
	return o2.Send(text)
}

// ---- 辅助 ----

// containsErr 判断 err 链里是否含 target（不引 errors.Is 以兼容包装方式）。
func containsErr(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	if err == target {
		return true
	}
	return strings.Contains(err.Error(), target.Error())
}

// sortedChannelNames 返回排序后的渠道名，用于稳定输出。
func sortedChannelNames(m map[string]imChannel) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
