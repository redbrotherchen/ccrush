// Package weixin 只用标准库实现个人微信的 ilink bot 协议。
//
// 重要澄清：这条渠道对接的是 https://ilinkai.weixin.qq.com 的 ilink bot HTTP API
// （与 OpenClaw 的 openclaw-weixin 插件同一后端），**既不是微信公众号，
// 也不是企业微信**。个人微信没有官方开放协议，ilink 是目前可用的通道。
//
// 协议本身很小：
//  1. Authorization: Bearer <token>（token 由用户/上游配发，不是 appid+secret 换的）
//  2. 长轮询 getUpdates 取新消息（默认 35 秒超时，服务端会挂起）
//  3. sendMessage 回复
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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
type Message struct {
	MsgID        string `json:"msg_id"`
	From         string `json:"from"`
	Content      string `json:"content"`
	Type         string `json:"type"`
	Time         int64  `json:"time"`
	MessageID    int64  `json:"message_id"`
	Seq          int64  `json:"seq"`
	CreateTimeMs int64  `json:"create_time_ms"`
	ContextToken string `json:"context_token"`
}

// getUpdatesResp 是长轮询的响应。
type getUpdatesResp struct {
	Ret     int       `json:"ret"`
	Errcode int       `json:"errcode"`
	Errmsg  string    `json:"errmsg"`
	Buf     string    `json:"buf"`
	Msgs    []Message `json:"msgs"`
}

// getUpdates 长轮询取新消息。buf 是上一次返回的游标，首次传空。
func (c Config) getUpdates(ctx context.Context, client *http.Client, buf string, timeoutMs int) (*getUpdatesResp, error) {
	body, err := json.Marshal(map[string]any{
		"buf":        buf,
		"timeout_ms": timeoutMs,
	})
	if err != nil {
		return nil, err
	}
	url := c.baseURL() + "/getUpdates"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)

	if client == nil {
		// 长轮询要比重试间隔长，超时按长轮询时长再加 10 秒余量
		client = &http.Client{Timeout: time.Duration(timeoutMs)*time.Millisecond + 10*time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("weixin getUpdates: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("weixin getUpdates: http %d %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var out getUpdatesResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("weixin getUpdates: 解析失败 %s", truncate(string(raw), 200))
	}
	if out.Errcode == SessionExpiredErrcode {
		return nil, fmt.Errorf("%w", ErrContextTokenExpired)
	}
	if out.Ret != 0 || out.Errcode != 0 {
		return nil, fmt.Errorf("weixin getUpdates: ret=%d errcode=%d %s", out.Ret, out.Errcode, out.Errmsg)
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
	body, err := json.Marshal(map[string]any{
		"to":            to,
		"content":       content,
		"type":          "text",
		"context_token": contextToken,
	})
	if err != nil {
		return nil, err
	}
	url := c.baseURL() + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)

	if client == nil {
		client = &http.Client{Timeout: DefaultAPITimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("weixin sendMessage: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out SendResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("weixin sendMessage: 解析失败 %s", truncate(string(raw), 200))
	}

	if out.Errcode == SessionExpiredErrcode {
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
}

// NewContextStore 创建空的 context_token 存储。
func NewContextStore() *ContextStore {
	return &ContextStore{
		tokens:    make(map[string]string),
		updatedAt: make(map[string]time.Time),
	}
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
	var buf string
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		resp, err := c.getUpdates(ctx, client, buf, timeoutMs)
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
		if resp.Buf != "" {
			buf = resp.Buf
		}
		for i := range resp.Msgs {
			m := &resp.Msgs[i]
			// 入站即刷新：context_token 随消息下发，收到就更新，
			// 这是它能"自动续期"的全部来源。
			if c.Contexts != nil && m.ContextToken != "" {
				c.Contexts.Refresh(m.From, m.ContextToken, time.Now())
			}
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
