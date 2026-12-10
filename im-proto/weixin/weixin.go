// Package weixin 只用标准库实现个人微信的 ilink bot 协议。
//
// 重要澄清：这条渠道对接的是 https://ilinkai.weixin.qq.com 的 ilink bot HTTP API
// （与 OpenClaw 的 openclaw-weixin 插件同一后端），**既不是微信公众号，
// 也不是企业微信**。个人微信没有官方开放协议，ilink 是目前可用的通道。
//
// 协议路径与请求格式**以 picoclaw 的 pkg/channels/weixin/api.go 为准**（2026-12-10
// 实测确认，早先写的 /getUpdates 全部返回 404 是错的）。真实协议：
//  1. POST /ilink/bot/getupdates 长轮询取消息，POST /ilink/bot/sendmessage 回复；
//  2. 除 Authorization: Bearer <token> 外，还必须带四个专属头（见 post 函数）：
//     iLink-App-Id / iLink-App-ClientVersion / AuthorizationType / X-WECHAT-UIN，
//     少一个就会被服务端静默 404；
//  3. 请求体带 base_info.channel_version，游标走 get_updates_buf；
//  4. 消息正文在 item_list 里（type=1 文本 / type=3 语音转写），不是顶层 content。
//
// # 两个 token 必须分清（这是最容易搞错的地方）
//
//  1. **认证 Bearer token**：连接 ilink 网关的凭据，用户/上游配发，
//     放在 Authorization 头里。**它不会过期**——配一次长期有效，
//     只有用户主动在网关侧吊销/换发才失效。
//  2. **context_token**：业务层的会话上下文令牌，随每条入站消息下发
//     （getUpdates 返回的消息体里带 context_token 字段）。收到消息时
//     自动刷新并按对端保存，发送时随请求带上。**它 24 小时过期**：
//     超过 24 小时没有新的入站消息，该对端的 context_token 就失效，
//     必须等对方再发一条消息才能重新拿到。
//
// 关键：不要把两者搞反。会过期的是 context_token（自动续期，
// 有人说话就一直是新的），不是 Bearer token（永不过期，配好就不用管）。
//
// # 平台硬限制（针对认证 token）
//
//  1. **每个 token 每 24 小时最多 10 条主动消息**。超了返回 ret=-2
//     （"prepare failed"）。penalty 期内的继续尝试会延长惩罚，必须
//     本地记账 + 失败即停，不能退避重试。
//  2. 服务端 errcode=-14 表示**该对端的 context_token 已过期**
//     （典型原因：24 小时内对方没发过消息），不是 Bearer token 失效。
//     处理方式是提示「等对方发一条消息」，而不是换 token。
//
// 配额只数「主动/独立消息」，被动回复不占配额；但主动与被动都要带
// 对端的 context_token，而它由入站消息维持——超过 24 小时无人说话
// 就没有可用的 context_token，此时无法发送。
//
// # 一个 claw 只能绑一个 agent
//
// 微信 claw（ilink bot）侧**同一时间只允许绑定一个 agent 连接**：
// 再绑另一个 agent 会把前一个踢下线。所以同一个 Bearer token 不能
// 同时给两套后端用；迁移后端必须先断开旧连接。这不是本实现的限制，
// 是平台侧的会话绑定语义。
//
// 注：goim 的 defaultBurstLimit=4、注释"约 5-6 条/天"是它踩坑后设的
// 保守本地阈值（源码标注为 roughly 实测），不是平台上限。本实现按
// 平台真实上限 10 条/24h 记账。
package weixin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBaseURL         = "https://ilinkai.weixin.qq.com"
	DefaultLongPollTimeout = 35 * time.Second
	DefaultAPITimeout      = 15 * time.Second
	maxResponseBody        = 64 << 20

	// DefaultDailySendLimit 是平台真实上限：每个 token 每 24 小时 10 条主动消息。
	DefaultDailySendLimit = 10
	// DefaultSendWindow 是主动消息的配额窗口。
	DefaultSendWindow = 24 * time.Hour
	// DefaultContextTTL 是**对端 context_token** 的有效期。
	//
	// 注意：这不是 Bearer token 的有效期——Bearer token 不会过期。
	// context_token 由入站消息刷新，超过这个时长没有新消息就失效。
	DefaultContextTTL = 24 * time.Hour

	// SessionExpiredErrcode 是 token 过期时服务端返回的 errcode。
	SessionExpiredErrcode = -14
	// RetThrottled 是超过发送配额时返回的 ret。
	RetThrottled = -2

	// 以下常量来自 picoclaw pkg/channels/weixin/api.go，是 ilink 网关的硬性要求。
	iLinkAppID = "bot"
	// 对齐官方 @tencent-weixin/openclaw-weixin v2.4.10（用户实测这套参数消息能到微信）：
	//   iLink-App-ClientVersion = (2<<16)|(4<<8)|10 = 131594
	//   base_info.channel_version = "2.4.10"，bot_agent = "CCrush"
	// 之前抄 picoclaw 的 2.1.1/131329，HTTP 200 但消息不投递到微信客户端。
	iLinkClientVersion   = 131594
	channelVersion       = "2.4.10"
	botAgent             = "CCrush"
	messageItemTypeText  = 1
	messageItemTypeVoice = 3
	messageTypeBot       = 2
	messageStateFinish   = 2
)

// Config 是个人微信 ilink 通道的配置。
type Config struct {
	// Token 是 ilink bot 的 Bearer token。
	//
	// 它**不会过期**，配好之后长期有效；只有用户在上游主动吊销/换发才失效。
	// 会过期的是 context_token（见 Contexts），别把两者搞反。
	Token string
	// TokenIssuedAt 是配置写入时间，**仅用于界面展示**，不参与过期判断。
	//
	// Bearer token 永不过期，所以这里不再驱动任何本地过期逻辑。
	TokenIssuedAt time.Time
	// BaseURL 留空则用官方地址，便于指向自建代理。
	BaseURL string
	// LongPollSeconds 长轮询挂起时长，留空默认 35。
	LongPollSeconds int
	// DailySendLimit 主动消息配额，留空用 DefaultDailySendLimit（10）。
	// 设为负数可关闭本地配额记账（不建议，会打到平台限流）。
	DailySendLimit int
	// SendWindow 配额窗口，留空用 DefaultSendWindow（24h）。
	SendWindow time.Duration
	// Contexts 是对端 context_token 存储。留空则 Poll 不自动记录，
	// 调用方需自行从 Message.ContextToken 取值并保存。
	Contexts *ContextStore
}

// Send 是对 SendText 的便利封装：自动从 Contexts 里取该对端的 context_token。
//
// 取不到时返回 ErrMissingContextToken——这通常意味着对方还没发过消息。
func (c Config) Send(ctx context.Context, client *http.Client, to, content string) (*SendResult, error) {
	if c.Contexts == nil {
		return nil, ErrMissingContextToken
	}
	tok := c.Contexts.Get(to)
	if strings.TrimSpace(tok) == "" {
		return nil, ErrMissingContextToken
	}
	return c.SendText(ctx, client, to, content, tok)
}

func (c Config) baseURL() string {
	if c.BaseURL != "" {
		return c.BaseURL
	}
	return DefaultBaseURL
}

func (c Config) longPoll() time.Duration {
	if c.LongPollSeconds > 0 {
		return time.Duration(c.LongPollSeconds) * time.Second
	}
	return DefaultLongPollTimeout
}

func (c Config) sendLimit() int {
	if c.DailySendLimit != 0 {
		return c.DailySendLimit
	}
	return DefaultDailySendLimit
}

func (c Config) sendWindow() time.Duration {
	if c.SendWindow > 0 {
		return c.SendWindow
	}
	return DefaultSendWindow
}

// TokenExpired 恒为 false：Bearer token 不会过期。
//
// 保留这个方法只是为了不破坏既有调用方的编译；任何「本地判断 token 过期」
// 的逻辑都是错的——真失效时由服务端返回 errcode，交给通信层兜底。
func (c Config) TokenExpired(now time.Time) bool {
	return false
}

// ContextExpired 判断某个对端的 context_token 是否已过期。
//
// context_token 由入站消息刷新，超过 DefaultContextTTL 没有新消息即失效；
// 此时无法向该对端发送（必须先等对方再发一条消息）。
// 没有记录过该对端时返回 true——那种情况下本来就没有可用 token。
func (c Config) ContextExpired(now time.Time, peer string) bool {
	if c.Contexts == nil {
		return true
	}
	t, ok := c.Contexts.UpdatedAt(peer)
	if !ok {
		return true
	}
	return now.Sub(t) >= DefaultContextTTL
}

// ContextRemaining 返回某个对端 context_token 的剩余有效期。
//
// 没有记录（或已过期）时返回 0。
func (c Config) ContextRemaining(now time.Time, peer string) time.Duration {
	if c.Contexts == nil {
		return 0
	}
	t, ok := c.Contexts.UpdatedAt(peer)
	if !ok {
		return 0
	}
	left := DefaultContextTTL - now.Sub(t)
	if left < 0 {
		return 0
	}
	return left
}

// Message 是一条微信消息。
//
// ContextToken 是随入站消息下发的会话上下文令牌。它**不是认证凭据**，
// 收到消息时自动刷新、按对端保存，发送时必须原样带回。
// Message 是一条微信消息。
//
// 字段对齐 picoclaw 的 WeixinMessage：正文**不在顶层**，而在 ItemList 里
// （type=1 文本、type=3 语音转写）。为了兼容既有调用方，Text() 统一提取正文，
// From 取 from_user_id，MsgID 取 message_id。
type Message struct {
	Seq          int           `json:"seq,omitempty"`
	MessageID    int64         `json:"message_id,omitempty"`
	FromUserID   string        `json:"from_user_id,omitempty"`
	ToUserID     string        `json:"to_user_id,omitempty"`
	ClientID     string        `json:"client_id,omitempty"`
	CreateTimeMs int64         `json:"create_time_ms,omitempty"`
	UpdateTimeMs int64         `json:"update_time_ms,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	GroupID      string        `json:"group_id,omitempty"`
	MessageType  int           `json:"message_type,omitempty"`
	MessageState int           `json:"message_state,omitempty"`
	ItemList     []MessageItem `json:"item_list,omitempty"`
	ContextToken string        `json:"context_token,omitempty"`

	// 下面是兼容字段，由 Text()/适配层填充，不来自 JSON。
	From    string `json:"-"`
	Content string `json:"-"`
	MsgID   string `json:"-"`
}

// MessageItem 是消息体里的一个内容项（文本 / 语音转写 / 图片 / 文件）。
type MessageItem struct {
	Type     int       `json:"type,omitempty"`
	TextItem *TextItem `json:"text_item,omitempty"`
	// 语音的转写文本也放在 TextItem 里（picoclaw types.go 同款）。
}

// TextItem 是文本项的正文。
type TextItem struct {
	Text string `json:"text,omitempty"`
}

// Text 提取消息正文：遍历 item_list，拼接文本项与语音转写。
// 图片 / 文件只给占位符，与上层的「不支持富媒体」现实一致。
func (m *Message) Text() string {
	var parts []string
	for _, item := range m.ItemList {
		switch item.Type {
		case messageItemTypeText, messageItemTypeVoice:
			if item.TextItem != nil && item.TextItem.Text != "" {
				parts = append(parts, item.TextItem.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// getUpdatesResp 是长轮询的响应。
// 游标用 GetUpdatesBuf（picoclaw state.go 持久化的就是它）；SyncBuf 也返回但不用于推进。
type getUpdatesResp struct {
	Ret                  int       `json:"ret"`
	Errcode              int       `json:"errcode"`
	Errmsg               string    `json:"errmsg"`
	Msgs                 []Message `json:"msgs"`
	SyncBuf              string    `json:"sync_buf"`
	GetUpdatesBuf        string    `json:"get_updates_buf"`
	LongpollingTimeoutMs int       `json:"longpolling_timeout_ms"`
}

// post 是 ilink 网关的统一 POST：拼 URL、塞四个必需头、解析错误。
//
// 【为什么这五个头一个都不能少】实测：只带 Authorization 时所有路径都返回
// 404 空 body（不是 401！），加上 iLink-App-Id / iLink-App-ClientVersion /
// AuthorizationType / X-WECHAT-UIN 后才正常。这是 picoclaw api.go 的做法，
// 服务端把「请求不像官方客户端」静默成 404，排查时极具误导性。
func (c Config) post(ctx context.Context, client *http.Client, endpoint string, body any, out any, needAuth bool) error {
	u, err := url.Parse(c.baseURL())
	if err != nil {
		return err
	}
	// path.Join 会消掉 baseURL 的尾斜杠，兼容用户填 https://host/ 的情况。
	u.Path = path.Join(u.Path, endpoint)

	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("iLink-App-Id", iLinkAppID)
	req.Header.Set("iLink-App-ClientVersion", strconv.Itoa(iLinkClientVersion))
	if needAuth {
		req.Header.Set("AuthorizationType", "ilink_bot_token")
		req.Header.Set("X-WECHAT-UIN", randomWechatUIN())
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultAPITimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("weixin post %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("weixin post %s: http %d %s", endpoint, resp.StatusCode, truncate(string(raw), 200))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("weixin post %s: 解析失败 %s", endpoint, truncate(string(raw), 200))
		}
	}
	return nil
}

// randomWechatUIN 生成一个随机的 X-WECHAT-UIN 头值：4 字节 uint32 十进制串再 base64。
// picoclaw api.go 同款；服务端似乎用它做设备指纹，缺了会 404。
func randomWechatUIN() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	n := binary.BigEndian.Uint32(b[:])
	return base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(n), 10)))
}

// getUpdates 长轮询取新消息。cursor 是上一次返回的 get_updates_buf，首次传空。
func (c Config) getUpdates(ctx context.Context, client *http.Client, cursor string, timeoutMs int) (*getUpdatesResp, error) {
	body := map[string]any{
		"get_updates_buf": cursor,
		"base_info":       map[string]string{"channel_version": channelVersion, "bot_agent": botAgent},
	}
	if timeoutMs > 0 {
		body["timeout_ms"] = timeoutMs
	}
	var out getUpdatesResp
	if err := c.post(ctx, client, "ilink/bot/getupdates", body, &out, true); err != nil {
		return nil, err
	}
	// picoclaw state.go:119 同款：ret 或 errcode 任一为 -14 即会话过期。
	if out.Ret == SessionExpiredErrcode || out.Errcode == SessionExpiredErrcode {
		return nil, fmt.Errorf("%w", ErrContextTokenExpired)
	}
	if out.Ret != 0 || out.Errcode != 0 {
		return nil, fmt.Errorf("weixin getUpdates: ret=%d errcode=%d %s", out.Ret, out.Errcode, out.Errmsg)
	}
	// 把消息正文与兼容字段填好，调用方无需知道 item_list 的存在。
	for i := range out.Msgs {
		m := &out.Msgs[i]
		m.From = m.FromUserID
		m.Content = m.Text()
		// 【message_id 为 0 时不能当 msgID】微信部分消息的 message_id 是 0，
		// 若照搬成 "0"，桥接层去重会把**所有后续消息**当成同一条重复消息挡掉——
		// 真机踩过：微信入站日志有「入站」，却再也不出现「收到消息」。
		// 没有可靠 id 就留空，让去重放弃（宁可重复也不要漏消息）。
		if m.MessageID != 0 {
			m.MsgID = strconv.FormatInt(m.MessageID, 10)
		}
	}
	return &out, nil
}

// 语义化错误，方便调用方 switch 处理（而不是比字符串）。
var (
	// ErrContextTokenExpired 表示 errcode=-14：**对端 context_token 已过期**。
	//
	// 注意不是 Bearer token 过期（Bearer token 永不过期）。典型原因是该对端
	// 超过 24 小时没发过消息，context_token 因此失效；等对方再发一条即可恢复。
	ErrContextTokenExpired = fmt.Errorf("weixin: 该对端的 context_token 已过期（24 小时内对方没发过消息），等对方再发一条消息即可恢复")
	// ErrQuotaExceeded 表示主动消息配额已用尽（每 token 每 24h 10 条）。
	ErrQuotaExceeded = fmt.Errorf("weixin: 主动消息配额已用尽（每 token 每 24 小时 10 条），被动回复不受此限")
	// ErrMissingContextToken 表示缺少 context_token。
	// 它由入站消息下发，不是认证凭据；长时间无入站消息就无从获得。
	ErrMissingContextToken = fmt.Errorf("weixin: 缺少 context_token（由入站消息下发，需先收到该对端的消息）")
)

// SendResult 是发消息的结果。
type SendResult struct {
	Ret     int    `json:"ret"`
	Errcode int    `json:"errcode"`
	Errmsg  string `json:"errmsg"`
	MsgID   string `json:"msg_id"`
}

// SendText 发一条文本消息。
//
// 配额语义：调用方应通过 SendQuota 记账区分主动消息与被动回复。
// 这里只负责把平台返回的 ret=-2（超配额）和 errcode=-14（token 过期）
// 转成可判断的语义化错误。
func (c Config) SendText(ctx context.Context, client *http.Client, to, content, contextToken string) (*SendResult, error) {
	// context_token 是发送的**必填**字段：它是入站消息下发的会话令牌，
	// 不是认证凭据。缺了平台直接拒绝（goim 会提前报 context_token is required for send）。
	if strings.TrimSpace(contextToken) == "" {
		return nil, ErrMissingContextToken
	}
	// picoclaw 的 SendMessageReq：msg.item_list 里放正文，顶层带 base_info。
	// 不再是早先那套 {"to","content","type"} ——那是错的格式。
	// 对齐 openclaw v2.4.10 buildTextMessageReq：msg 必须带 from_user_id:"" 和
	// client_id（唯一），base_info 带 bot_agent。缺 client_id 时服务端虽返回 200，
	// 但消息不会真正投递到微信客户端——这是「日志说已送出、用户却收不到」的根因。
	body := map[string]any{
		"msg": map[string]any{
			"from_user_id":  "",
			"to_user_id":    to,
			"client_id":     newClientID(),
			"context_token": contextToken,
			"message_type":  messageTypeBot,
			"message_state": messageStateFinish,
			"item_list": []map[string]any{
				{
					"type":      messageItemTypeText,
					"text_item": map[string]string{"text": content},
				},
			},
		},
		"base_info": map[string]string{"channel_version": channelVersion, "bot_agent": botAgent},
	}
	var out SendResult
	if err := c.post(ctx, client, "ilink/bot/sendmessage", body, &out, true); err != nil {
		return nil, err
	}

	if out.Ret == SessionExpiredErrcode || out.Errcode == SessionExpiredErrcode {
		return &out, ErrContextTokenExpired
	}
	// ret=-2 是触发平台限流/配额，penalty 期间继续打会延长惩罚期，必须停手
	if out.Ret == RetThrottled {
		return &out, ErrQuotaExceeded
	}
	if out.Ret != 0 || out.Errcode != 0 {
		return &out, fmt.Errorf("weixin sendMessage: ret=%d errcode=%d %s", out.Ret, out.Errcode, out.Errmsg)
	}
	return &out, nil
}

// SendQuota 在本地按滑动窗口记账「主动消息」配额，避免打到平台限流。
//
// 为什么必须本地记账：平台超配额返回 ret=-2 且**继续尝试会延长惩罚期**，
// 所以失败即停（fail fast）远好于盲目重试。被动回复不该记入配额
// （goim 的 issue #1742 就是因为把回复算进配额，导致机器人被自己锁死）。
type SendQuota struct {
	mu     sync.Mutex
	times  []time.Time
	limit  int
	window time.Duration
}

// NewSendQuota 按 Config 构造配额账本。limit<=0 或窗口<=0 时用默认值。
func NewSendQuota(cfg Config) *SendQuota {
	return &SendQuota{
		limit:  cfg.sendLimit(),
		window: cfg.sendWindow(),
	}
}

// Allow 判断现在能否再发一条主动消息。返回 false 时 remaining 为 0。
//
// 注意：Allow **不**消耗配额，需要成功后调用 Consume，避免发送失败也占额度。
func (q *SendQuota) Allow(now time.Time) (ok bool, used, limit int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.limit <= 0 {
		return true, 0, 0
	}
	q.trimLocked(now)
	return len(q.times) < q.limit, len(q.times), q.limit
}

// Consume 记录一条已成功发出的主动消息。
func (q *SendQuota) Consume(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.trimLocked(now)
	q.times = append(q.times, now)
}

// Reset 清空记账（换新 token 时调用，因为配额是按 token 计的）。
func (q *SendQuota) Reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.times = nil
}

// trimLocked 丢掉窗口外的记录。调用方须持锁。
func (q *SendQuota) trimLocked(now time.Time) {
	cut := now.Add(-q.window)
	i := 0
	for i < len(q.times) && !q.times[i].After(cut) {
		i++
	}
	if i > 0 {
		q.times = append(q.times[:0], q.times[i:]...)
	}
}

// ContextStore 按对端保存 context_token。
//
// 这是 ilink 的核心机制：context_token 随**每条入站消息**下发，
// 收到就刷新覆盖。它不是认证凭据，也不需要用户手动更新——
// 只要还有入站消息，它就一直是有效的。
//
// 发送（无论被动回复还是主动推送）都必须带上对应对端的 context_token，
// 因此长时间无入站消息的对端会发不出去，这是平台的会话绑定语义。
type ContextStore struct {
	mu     sync.RWMutex
	tokens map[string]string
	// updatedAt 记录每个对端最后一次刷新时间，便于 UI 判断新鲜度。
	updatedAt map[string]time.Time
	// path 非空时，每次 Refresh 都落盘、启动时 Load 恢复。
	//
	// 【为什么必须持久化】context_token 是平台下发的会话令牌，只随入站消息出现。
	// 若只放内存，crush 重启 / 用户改一次配置触发 reload 就会丢——表现为
	// 「明明刚收到过消息，回复却说缺少 context_token」（真机踩过）。
	// picoclaw 的 restoreContextTokens/persistContextTokens 就是干这个的。
	path string
}

// contextFile 是落盘的 JSON 结构，与 picoclaw 的 contextTokensFile 对齐。
type contextFile struct {
	Tokens map[string]string `json:"tokens"`
}

// NewContextStore 创建空的 context_token 存储。
func NewContextStore() *ContextStore {
	return &ContextStore{
		tokens:    make(map[string]string),
		updatedAt: make(map[string]time.Time),
	}
}

// NewContextStoreAt 创建带持久化路径的存储，并把磁盘上已有的令牌读回来。
//
// 路径读不出来时静默跳过（首次运行文件不存在是正常情况），
// 只有真的读坏了才记日志——不该因为一个缓存文件让渠道起不来。
func NewContextStoreAt(path string) *ContextStore {
	s := NewContextStore()
	s.path = path
	if path == "" {
		return s
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	var f contextFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return s
	}
	now := time.Now()
	for peer, tok := range f.Tokens {
		if strings.TrimSpace(tok) != "" {
			s.tokens[peer] = tok
			// 恢复的令牌不知道原始刷新时间，按「现在」算，避免刚启动就被判过期。
			s.updatedAt[peer] = now
		}
	}
	return s
}

// saveLocked 把令牌落盘。调用方持锁。写失败只影响下次重启，不影响本次运行。
func (s *ContextStore) saveLocked() {
	if s.path == "" {
		return
	}
	raw, err := json.Marshal(contextFile{Tokens: s.tokens})
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

// Refresh 用入站消息里的 context_token 覆盖旧值。空值忽略（不覆盖已有值）。
func (s *ContextStore) Refresh(peer, token string, now time.Time) bool {
	peer, token = strings.TrimSpace(peer), strings.TrimSpace(token)
	if peer == "" || token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = make(map[string]string)
		s.updatedAt = make(map[string]time.Time)
	}
	s.tokens[peer] = token
	s.updatedAt[peer] = now
	s.saveLocked()
	return true
}

// Get 取某个对端的 context_token。
func (s *ContextStore) Get(peer string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tokens[peer]
}

// UpdatedAt 返回该对端最后一次刷新时间。
func (s *ContextStore) UpdatedAt(peer string) (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.updatedAt[peer]
	return t, ok
}

// Peers 返回已记录的对端列表。
func (s *ContextStore) Peers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.tokens))
	for k := range s.tokens {
		out = append(out, k)
	}
	return out
}

// Poll 持续长轮询，把每条消息交给 onMessage，直到 ctx 取消。
//
// 服务端回 errcode=-14 时**不重试**，直接返回 ErrContextTokenExpired——
// 那是该对端的 context_token 过期（24 小时内对方没发过消息），
// 盲目重试只会一直失败，要么等对方发消息、要么放弃。
// 其他网络错误用指数退避重连（1s 起，翻倍，上限 30s）。
func (c Config) Poll(ctx context.Context, client *http.Client, onMessage func(*Message) error) error {
	if c.Token == "" {
		return fmt.Errorf("weixin: Token 必填（ilink bot Bearer token）")
	}
	timeoutMs := int(c.longPoll() / time.Millisecond)
	var cursor string
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		resp, err := c.getUpdates(ctx, client, cursor, timeoutMs)
		if err != nil {
			// token 过期是终态，重试无意义
			if isContextTokenExpired(err) {
				return ErrContextTokenExpired
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second // 成功一轮就重置退避
		// 游标用服务端下发的 get_updates_buf 推进（picoclaw 同款）。
		if resp.GetUpdatesBuf != "" {
			cursor = resp.GetUpdatesBuf
		}
		// 服务端可以动态调整长轮询超时，跟随它以免频繁空轮询。
		if resp.LongpollingTimeoutMs > 0 {
			timeoutMs = resp.LongpollingTimeoutMs
		}
		for i := range resp.Msgs {
			m := &resp.Msgs[i]
			// 入站即刷新：context_token 随消息下发，收到就更新，
			// 这是它能"自动续期"的全部来源。
			//
			// 【诊断日志】context_token 为空是「能收不能回」的直接原因，
			// 但空值本身不会报错，排查时只能靠这行。只打长度与是否有值，
			// 不打令牌内容。
			tokenLen := len(m.ContextToken)
			if c.Contexts != nil && m.ContextToken != "" {
				c.Contexts.Refresh(m.From, m.ContextToken, time.Now())
			}
			log.Printf("weixin 入站：peer=%s tokenLen=%d msgID=%q seq=%d（tokenLen=0 表示服务端未下发 context_token）",
				shortPeerForLog(m.From), tokenLen, m.MsgID, m.Seq)
			if onMessage != nil {
				_ = onMessage(m)
			}
		}
	}
}

func isContextTokenExpired(err error) bool {
	return err != nil && (err == ErrContextTokenExpired || containsErr(err, ErrContextTokenExpired))
}

func containsErr(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	return len(err.Error()) >= len(target.Error()) &&
		bytes.Contains([]byte(err.Error()), []byte(target.Error()))
}

// cleanInbound 剥离控制字符与首尾空白，**纯字节操作**，不逐字节转 rune。
func cleanInbound(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 && s[i] != '\n' && s[i] != '\t' {
			continue
		}
		out = append(out, s[i])
	}
	return string(bytes.TrimSpace(out))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// shortPeerForLog 脱敏后只留首尾 4 字符，日志里不该出现完整 peer id。
func shortPeerForLog(peer string) string {
	if len(peer) <= 12 {
		return peer
	}
	return peer[:4] + "…" + peer[len(peer)-4:]
}

// newClientID 生成出站消息的唯一 client_id，格式对齐 openclaw：
// ccrush:<unix毫秒>-<8 位 hex>。服务端用它做消息追踪，缺了消息不投递。
func newClientID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("ccrush:%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
