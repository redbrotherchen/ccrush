// IM 消息桥：把 IM 入站消息交给 crush 的 agent，再把 agent 的回复发回 IM。
//
// 【为什么走 session API 而不是 MCP】
// MCP 是给「模型主动调用外部工具」用的，方向是 agent → 外部。IM 的场景反过来：
// 外部消息进来，要**驱动**一个 agent 跑一轮，然后把结果送出去。这是会话控制，
// 正好是 `POST /v1/workspaces/{id}/agent` 的语义（202 Accepted，异步跑一轮）。
// 用 MCP 会绕一大圈：得先让模型主动去「查有没有新消息」，既不会及时，又占用了
// 本该给真实工具的调用预算。
//
// 【一轮对话怎么走】
//  1. 入站消息 → 找到（或创建）该对端的会话；
//  2. SendMessage(session_id, prompt) → crush 开始跑；
//  3. 轮询 GetSessionMessages，等会话空闲且出现新的 assistant 文本；
//  4. 把该文本 Send 回 IM。
//
// 【为什么轮询而不是订阅 SSE】
// SSE 事件流是按 workspace 订阅的（`events.Subscribe`），一条流的消费者是
// hub——多一个消费者就要改 hub 的分发逻辑，而且 IM 侧只关心「某一轮跑完了」，
// 不关心逐字增量。调度 15 秒轮询一次、只在有在途轮次时读消息，代价可忽略。
// 这是**有意的取舍**，不是偷懒：改成 SSE 也没有更正确，只是把复杂度搬到别处。
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"ccrush/internal/crushapi"
)

const (
	// imPollIdle 是空闲时的轮询间隔（没有在途轮次）。
	imPollIdle = 15 * time.Second
	// imPollBusy 是有在途轮次时的轮询间隔。
	imPollBusy = 2 * time.Second
	// imTurnTimeout 是单轮回复的最长等待时间。超时就放弃回复但**保留会话**，
	// 因为 agent 可能还在跑（长任务很正常），硬杀会丢上下文。
	imTurnTimeout = 10 * time.Minute
	// imReplyMaxBytes 是单条回复的长度上限。IM 侧普遍有消息长度限制
	// （微信约 2048 字），超长要截断而不是让平台报错。
	imReplyMaxBytes = 1800
	// imHistoryWindow 是拉取历史消息时看最近多少条。agent 一轮可能产生
	// 十几条（含工具调用），窗口取 100 足够判断「这一轮的新回复在哪」。
	imHistoryWindow = 100
)

// imTurn 是一次在途的 agent 轮次。
type imTurn struct {
	channel string
	peer    string
	// sessionID 是本轮用的会话。
	sessionID string
	// baseMsgID 是发起前最后一条消息的 id，用来划出「本轮新增」的边界。
	//
	// 用 id 而不是数量：消息可能被压缩（/compact）而数量减少，id 边界更稳。
	baseMsgID string
	// startedAt 用于超时判定。
	startedAt time.Time
	// prompt 只用于日志（截断后），不落盘。
	prompt string
}

// imBridge 把渠道、会话映射与 crush 客户端缝在一起。
type imBridge struct {
	app    *app
	client *http.Client
	store  *imSessionStore

	mu       sync.Mutex
	channels map[string]imChannel
	// broken 记录构造失败的渠道及原因，供状态接口展示。
	broken map[string]string
	// pending 是在途轮次，key 是 channel:peer。同一个对端同时只允许一轮，
	// 否则两条消息会并发驱动同一个会话，回复交错、上下文错乱。
	pending map[string]*imTurn
	// cancel 用于停止轮询。
	cancel context.CancelFunc
	// running 表示桥接是否已启动。
	running bool
	// lastErr 是最近的发送错误，给状态接口看。
	//
	// 【必须与连接错误分开】发送失败与长连接失败是两件事，清理时机完全不同：
	// 发送错了要等下次发成功才该消失（用户申诉的正是这件事），而连接错了一次
	// 重连成功就不成立了。混在一个 map 里，要么连接断了以后永远挂着一条旧错，
	// 要么一次重连把刚发生的发送失败抹掉。
	lastErr map[string]string
	// lastConnErr 是最近一次长连接/长轮询失败的原因。重连开始即清，失败再写。
	lastConnErr map[string]string
	// seen 记录已处理过的入站消息（key = channel:msgID），用于去重。
	//
	// 【为什么必须有这一层】QQ/钉钉的网关长连在断线重连后会重放消息，
	// 微信长轮询的游标若回退也会重复。没有去重就会「一条消息触发两轮 agent、
	// 用户收到两条一样的回复」——真机已复现（QQ 双投递）。
	// 只保留最近 imDedupWindow 条，避免无限增长。
	seen map[string]struct{}
	// seenOrder 保证 seen 按插入顺序淘汰最旧的。
	seenOrder []string
}

// imDedupWindow 是去重表保留的消息条数。
//
// 取 2048：按一分钟十几条的节奏，够覆盖几小时；再大只是白占内存，
// 真正需要防的是「重连瞬间重放」，那通常只涉及最近几十条。
const imDedupWindow = 2048

// alreadySeen 记录并判断一条入站消息是否处理过。调用方持锁。
func (b *imBridge) alreadySeenLocked(id string) bool {
	if id == "" {
		// 没有 msgID 就没法去重，只能放行（比丢掉好）。
		return false
	}
	if _, ok := b.seen[id]; ok {
		return true
	}
	if b.seen == nil {
		b.seen = map[string]struct{}{}
	}
	b.seen[id] = struct{}{}
	b.seenOrder = append(b.seenOrder, id)
	if len(b.seenOrder) > imDedupWindow {
		drop := len(b.seenOrder) - imDedupWindow
		for _, old := range b.seenOrder[:drop] {
			delete(b.seen, old)
		}
		b.seenOrder = b.seenOrder[drop:]
	}
	return false
}

// newIMBridge 创建桥接。渠道在 Start 时按当时的凭据构造。
func newIMBridge(a *app, store *imSessionStore) *imBridge {
	return &imBridge{
		app:         a,
		client:      &http.Client{Timeout: 60 * time.Second},
		store:       store,
		channels:    map[string]imChannel{},
		broken:      map[string]string{},
		pending:     map[string]*imTurn{},
		lastErr:     map[string]string{},
		lastConnErr: map[string]string{},
	}
}

// Reload 按当前 .security.json 里的凭据重建渠道。
//
// 必须在保存凭据之后调用：用户填完飞书的 appId 再启动，否则永远是「未配置」。
func (b *imBridge) Reload() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reloadLocked()
}

// reloadLocked 重建渠道表。调用方持锁。
func (b *imBridge) reloadLocked() {
	b.channels = map[string]imChannel{}
	b.broken = map[string]string{}
	// 上一次的错误随旧渠道一起作废：凭据改了、渠道重建了，再展示旧错误
	// 只会让人以为「新配置也不对」。（真机上就这么误报过一条陈旧的 100016。）
	b.lastErr = map[string]string{}
	b.lastConnErr = map[string]string{}

	for _, name := range []string{"feishu", "dingtalk", "wecom", "qqbot", "weixin", "webhook"} {
		cfg := b.app.security.channel(name)
		if len(cfg) == 0 {
			// 完全没配，不算「坏」，只是没启用。
			continue
		}
		ch, err := buildIMChannel(name, cfg, b.client, b.store.dataDir)
		if err != nil {
			b.broken[name] = err.Error()
			log.Printf("IM 渠道 %s 未启用：%v", name, err)
			continue
		}
		b.channels[name] = ch
	}
}

// Start 启动桥接：注册回调并起轮询循环。
//
// 幂等：重复调用不会起两个循环。
func (b *imBridge) Start() {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return
	}
	b.reloadLocked()
	if len(b.channels) == 0 {
		b.mu.Unlock()
		log.Printf("IM 桥未启动：没有可用的渠道（先在「设置 → IM消息」里填凭据）")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.running = true
	names := sortedChannelNames(b.channels)
	b.mu.Unlock()

	b.app.setIMEnabled(true)
	log.Printf("IM 桥已启动，渠道：%s", strings.Join(names, ", "))
	go b.loop(ctx)
}

// Stop 停止桥接。
func (b *imBridge) Stop() {
	b.mu.Lock()
	if !b.running {
		b.mu.Unlock()
		return
	}
	b.running = false
	cancel := b.cancel
	b.cancel = nil
	b.mu.Unlock()
	b.app.setIMEnabled(false)
	if cancel != nil {
		cancel()
	}
	log.Printf("IM 桥已停止")
}

// Restore 在启动时恢复上一次的运行状态。
//
// 【为什么需要它】
// 用户点过「启动」之后，重启应用（或设备重启）不该让 IM 悄悄失联——那会表现成
// 「昨天还好好的，今天发消息没反应」。所以启动状态要落盘，进程起来时按它恢复。
//
// 状态存在 state.json 的 im_enabled 字段里，因为这是**界面偏好**（用户想不想开），
// 不是凭据。凭据在 .security.json，两者分开。
func (b *imBridge) Restore() {
	if !b.app.imEnabled() {
		return
	}
	b.Start()
}

// Running 返回是否在跑。
func (b *imBridge) Running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// Handler 返回某个渠道的回调 handler；渠道不存在或未启用时返回 nil。
//
// 路由在 main.go 里按 `/api/im/{channel}` 挂，这里只负责分发。
func (b *imBridge) Handler(channel string) http.HandlerFunc {
	b.mu.Lock()
	ch, ok := b.channels[strings.ToLower(channel)]
	b.mu.Unlock()
	if !ok {
		return nil
	}
	return ch.Handler(b.accept)
}

// accept 是渠道 handler 的入站回调。
//
// 关键决策：**同步处理**（在 handler 里把消息投给 agent 后立刻返回）。
// IM 平台普遍要求回调在几秒内响应，否则重试；而 agent 一轮可能跑几分钟。
// 所以这里只做「登记轮次」，真正的跑与回复交给 loop。
func (b *imBridge) accept(in imInbound) {
	if strings.TrimSpace(in.Text) == "" || strings.TrimSpace(in.Peer) == "" {
		return
	}
	key := imSessionKey(in.Channel, in.Peer)

	// 【去重必须在占位之前】重连重放的消息若先占位再被判重，
	// 会把真正的新消息误挡在「上一轮还在跑」外面。
	//
	// 注意：MsgID 为空时**不能**参与去重——拼出来是 "webhook:" 这种常量，
	// 第二条无 ID 消息会被当成重复丢掉（测试直接踩中）。
	// 没有 ID 就只能放行，靠「同一 peer 单轮」这条兜底。
	//
	// 【微信不参与去重】微信是长轮询 + get_updates_buf 游标，服务端本身不重放；
	// 而它的 message_id 实测并不可靠（可能为 0 或重复），拿去去重会误杀正常消息
	// ——真机踩过：微信入站日志有「入站」，却再也不出现「收到消息」。
	// QQ/钉钉是网关长连，断线重连会重放，才真正需要去重。
	dedupable := in.Channel != "weixin"
	b.mu.Lock()
	// 只有长连接渠道（qqbot/dingtalk）会在桥停止后因 ctx 取消时间差漏进残余
	// 消息；weixin 是 HTTP 长轮询，停止后 PollLoop 返回，且 HTTP 回调由回调层
	// 判 running。这里不拦 weixin，避免影响直接调用 accept 的回调测试。
	if !b.running && (in.Channel == "qqbot" || in.Channel == "dingtalk") {
		b.mu.Unlock()
		return
	}
	if dedupable && in.MsgID != "" && b.alreadySeenLocked(in.Channel+":"+in.MsgID) {
		b.mu.Unlock()
		log.Printf("IM %s：重复消息（msgID 已处理过），跳过（peer 已脱敏）", in.Channel)
		return
	}

	// 【必须在这里原子占位，不能等到 startTurn 的 goroutine 里再登记】
	// 早先的写法是「在这里查 pending，然后 startTurn 的 goroutine 里才写入」。
	// 这两步之间有窗口：用户连发两条，两条都能通过 `if busy` 检查，于是并发
	// 驱动同一个会话——回复交错、上下文串味。窗口很窄但真实存在（测试里要靠
	// 去掉 sleep 才复现），所以占位和检查必须在同一把锁里完成。
	//
	// 占位时还不知道 sessionID，先放一个只带 channel/peer 的壳；
	// startTurn 拿到会话后补全，失败则删除。
	if _, busy := b.pending[key]; busy {
		// 上一轮还没回完。直接丢掉新消息比排队更安全：排队会让用户连发三条
		// 后收到三段延迟很久的回复，而且顺序还可能乱。
		b.mu.Unlock()
		log.Printf("IM %s：上一轮还在跑，丢弃新消息（peer 已脱敏）", in.Channel)
		return
	}
	b.pending[key] = &imTurn{
		channel:   in.Channel,
		peer:      in.Peer,
		startedAt: time.Now(),
		prompt:    truncateRunes(in.Text, 40),
	}
	b.mu.Unlock()

	b.startTurn(in, key)
}

// startTurn 为一条入站消息建立会话并发起一轮。
//
// 调用前 accept 已经在 pending 里占了位（key 对应一个壳 turn），
// 所以这里只做「补全」和「失败时删除」。
func (b *imBridge) startTurn(in imInbound, key string) {
	// abandon 清掉占位并记下原因。所有失败路径都要走它——
	// 漏一个就会让该对端永久卡在「上一轮还在跑」。
	abandon := func(reason string) {
		b.mu.Lock()
		delete(b.pending, key)
		b.mu.Unlock()
		b.recordErr(in.Channel, reason)
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		// 【关键】crush 重启后 workspace registry 是空的，整表 re-claim 只在
		// ccrush 启动、服务面板 start/reload、添加工作区三个时刻做。IM 消息
		// 若先于这些时刻到达，这里只针对 preferred 路径单点补认领一次
		// （CreateWorkspace 幂等），避免每条入站消息都触发整表 re-claim。
		wsID, _, err := b.app.workspace(ctx)
		if err != nil && b.app.preferPath != "" {
			if _, cerr := b.app.crush.CreateWorkspace(ctx, b.app.preferPath, claimClientID); cerr == nil {
				wsID, _, err = b.app.workspace(ctx)
			}
		}
		if err != nil {
			abandon("取工作区失败：" + err.Error())
			return
		}

		sid, err := b.sessionFor(ctx, wsID, in)
		if err != nil {
			abandon("建会话失败：" + err.Error())
			return
		}

		// 记下边界：发起前的最后一条消息 id。
		baseID := ""
		if msgs, err := b.app.crush.GetSessionMessages(ctx, wsID, sid); err == nil && len(msgs) > 0 {
			baseID = msgs[len(msgs)-1].ID
		}

		b.mu.Lock()
		if t, ok := b.pending[key]; ok {
			t.sessionID = sid
			t.baseMsgID = baseID
		}
		b.mu.Unlock()

		log.Printf("IM %s 收到消息（%d 字），交给会话 %s", in.Channel, len([]rune(in.Text)), sid)
		if err := b.app.crush.SendMessage(ctx, wsID, crushapi.AgentMessage{
			SessionID: sid,
			Prompt:    in.Text,
		}); err != nil {
			abandon("发送给 crush 失败：" + err.Error())
			return
		}
	}()
}

// sessionFor 取该对端的会话；没有就建一个并落盘。
//
// 旧 session id 可能因为 workspace 重建而失效，所以取到时先验证一次
// （GetSession），失效就清掉重建。这一步是「IM 对端不失忆」的关键：
// 少了它，crush 重启后同一个用户会被当成新用户。
func (b *imBridge) sessionFor(ctx context.Context, wsID string, in imInbound) (string, error) {
	if sid, ok := b.store.Get(in.Channel, in.Peer); ok {
		if _, err := b.app.crush.GetSession(ctx, wsID, sid); err == nil {
			return sid, nil
		}
		// 失效了：清掉再建。会话内容在 crush 里可能还在（同一个 workspace
		// 下 id 不会变），但既然取不到就说明这个 workspace 已经不认识它了。
		_ = b.store.Delete(in.Channel, in.Peer)
		log.Printf("IM %s：旧会话已失效，重建", in.Channel)
	}

	title := fmt.Sprintf("IM %s · %s", in.Channel, shortPeer(in.Peer))
	sess, err := b.app.crush.CreateSession(ctx, wsID, title)
	if err != nil {
		return "", err
	}
	if err := b.store.Put(in.Channel, in.Peer, sess.ID, title); err != nil {
		// 落盘失败不算致命：本轮还能跑，只是下次会新建会话。
		log.Printf("IM %s：会话映射落盘失败：%v", in.Channel, err)
	}
	return sess.ID, nil
}

// loop 是主循环：检查在途轮次有没有跑完，跑完就取回复发出去。
func (b *imBridge) loop(ctx context.Context) {
	// 微信是长轮询，单独起一个 goroutine。
	b.startPollers(ctx)

	timer := time.NewTimer(imPollIdle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		b.mu.Lock()
		hasPending := len(b.pending) > 0
		b.mu.Unlock()

		if hasPending {
			b.checkPending(ctx)
		}

		next := imPollIdle
		if hasPending {
			next = imPollBusy
		}
		timer.Reset(next)
	}
}

// startPollers 为需要长轮询的渠道起 goroutine。
func (b *imBridge) startPollers(ctx context.Context) {
	b.mu.Lock()
	chans := make(map[string]imChannel, len(b.channels))
	for k, v := range b.channels {
		chans[k] = v
	}
	b.mu.Unlock()

	for name, ch := range chans {
		// 微信是 HTTP 长轮询，QQ 是 wss 长连。两者都需要一个"断了就重连"的
		// goroutine，只是每次循环调用的方法不同。这里按类型分派到同一个
		// 重连壳子里，避免把退避逻辑抄两遍（抄两遍迟早会有一种渠道忘记退避）。
		// 各渠道的 Loop 都需要 onIn 回调（收到消息交回桥接层），
		// 统一在这里绑定 b.accept，让 poll 变成无参的 func(ctx) error。
		var poll func(ctx context.Context) error
		switch c := ch.(type) {
		case *weixinChannel:
			poll = func(ctx context.Context) error { return c.PollLoop(ctx, b.accept) }
		case *qqbotChannel:
			poll = func(ctx context.Context) error { return c.ListenLoop(ctx, b.accept) }
		case *dingtalkChannel:
			poll = func(ctx context.Context) error { return c.ListenLoop(ctx, b.accept) }
		default:
			continue
		}

		go func(name string, poll func(context.Context) error) {
			log.Printf("IM %s 开始长连接收", name)
			for {
				if ctx.Err() != nil {
					return
				}
				// 【每次重连前清掉上一次的连接错误】
				// poll 只在断线时返回，所以「重连之后一直不返回」意味着这一次已经
				// 连上了。不在成功路径上清错，界面上就会一直挂着一条早已不成立的
				// 旧错误（真机表现：连接明明活着，却一直显示 invalid appid or secret）。
				b.clearConnErr(name)
				err := poll(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					b.recordConnErr(name, "连接失败："+err.Error())
					// 失败后退避，避免刷屏打上游 / 服务端拒绝后疯狂重连。
					select {
					case <-ctx.Done():
						return
					case <-time.After(10 * time.Second):
					}
				} else {
					// 正常返回（理论上不会发生，两个 Loop 只在断线/取消时退出）；
					// 短暂等一下再重连，避免空转打满 CPU。
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
				}
			}
		}(name, poll)
	}
}

// checkPending 检查每个在途轮次：跑完了就取回复发送。
func (b *imBridge) checkPending(ctx context.Context) {
	b.mu.Lock()
	keys := make([]string, 0, len(b.pending))
	for k := range b.pending {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// 复制出快照，避免持锁做 HTTP。
	turns := make(map[string]*imTurn, len(keys))
	for _, k := range keys {
		t := *b.pending[k]
		turns[k] = &t
	}
	b.mu.Unlock()

	for _, key := range keys {
		t := turns[key]
		if t == nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		b.pollTurn(cctx, key, t)
		cancel()
	}
}

// pollTurn 检查一轮是否结束；结束则发回复。
func (b *imBridge) pollTurn(ctx context.Context, key string, t *imTurn) {
	// 超时：放弃回复，但保留会话与映射。
	if time.Since(t.startedAt) > imTurnTimeout {
		b.mu.Lock()
		delete(b.pending, key)
		b.mu.Unlock()
		b.recordErr(t.channel, fmt.Sprintf("这一轮超过 %s 仍未完成，已放弃回复", imTurnTimeout))
		return
	}

	// 占位壳还没拿到 sessionID：说明 startTurn 还在建会话/取工作区。
	// 这不是错误，直接等下一轮即可——用空 id 去查只会得到一个 404 噪音。
	if t.sessionID == "" {
		return
	}

	wsID, _, err := b.app.workspace(ctx)
	if err != nil {
		return
	}

	msgs, err := b.app.crush.GetSessionMessages(ctx, wsID, t.sessionID)
	if err != nil {
		// 会话可能被删了（用户在 web 上删掉）。放弃本轮。
		b.mu.Lock()
		delete(b.pending, key)
		b.mu.Unlock()
		b.recordErr(t.channel, "读消息失败："+err.Error())
		return
	}

	// 判断「这一轮跑完了没有」：会话不再 busy。
	sess, err := b.app.crush.GetSession(ctx, wsID, t.sessionID)
	if err != nil {
		return
	}
	if sess.IsBusy {
		return
	}

	// 收集本轮新增的 assistant 文本。
	reply := collectNewAssistantText(msgs, t.baseMsgID)
	b.mu.Lock()
	delete(b.pending, key)
	b.mu.Unlock()

	if strings.TrimSpace(reply) == "" {
		// 这一轮没有产出文本（比如只调了工具、或者被用户中断）。
		// 不发送空消息——IM 平台上空消息会被拒，用户也会困惑。
		log.Printf("IM %s：本轮没有文本回复，跳过发送", t.channel)
		return
	}

	b.send(t.channel, t.peer, reply)
}

// send 把回复发回 IM。
func (b *imBridge) send(channel, peer, text string) {
	b.mu.Lock()
	ch, ok := b.channels[channel]
	b.mu.Unlock()
	if !ok {
		return
	}
	out := ch.Outbound()
	if out == nil {
		// 只能收不能回：明确记日志，并在状态接口里体现（reply_ready=false）。
		b.recordErr(channel, "该渠道尚未实现发送，回复未送出")
		log.Printf("IM %s：渠道不支持发送，回复丢弃（%d 字）", channel, len([]rune(text)))
		return
	}

	text = truncateRunes(text, imReplyMaxBytes)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := out.Send(ctx, peer, text); err != nil {
		b.recordErr(channel, "发送失败："+err.Error())
		log.Printf("IM %s：发送失败：%v", channel, err)
		return
	}
	b.clearErr(channel)
	log.Printf("IM %s：回复已送出（%d 字）", channel, len([]rune(text)))
}

// recordErr 记下最近一次错误。
func (b *imBridge) recordErr(channel, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastErr == nil {
		b.lastErr = map[string]string{}
	}
	b.lastErr[channel] = msg
}

// clearErr 清掉发送错误。
func (b *imBridge) clearErr(channel string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.lastErr, channel)
}

// recordConnErr 记下这一次长连接失败的原因。
func (b *imBridge) recordConnErr(channel, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastConnErr == nil {
		b.lastConnErr = map[string]string{}
	}
	b.lastConnErr[channel] = msg
}

// clearConnErr 清掉长连接错误：重连开始就清，失败再写，所以它只描述「当前
// 这一次连接」，不会变成历史遗留。
func (b *imBridge) clearConnErr(channel string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.lastConnErr, channel)
}

// Describe 返回桥接状态，给 `/api/im/status` 用。
//
// 刻意不输出 peer id 与 token：只给渠道名、是否可回复、问题描述。
//
// `active` 的含义是「这个渠道构造出来了」（凭据齐全、适配器建成功），**不是**
// 「长连接此刻活着」——后者在没有就绪回调前无法如实得知，写成「连着」就是
// 撒谎。构造失败的渠道走下面的 broken 分支，active=false。
func (b *imBridge) Describe() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()

	chans := make([]map[string]any, 0, len(b.channels)+len(b.broken))
	// 桥停止时：长连接渠道（qqbot/dingtalk）没有链路，必须报离线；
	// 其余渠道（含 weixin 的 HTTP 回调 / webhook / feishu）保持原有展示。
	if !b.running {
		hasPoller := false
		for _, name := range b.broken {
			if name == "qqbot" || name == "dingtalk" {
				hasPoller = true
			}
		}
		for _, ch := range b.channels {
			switch ch.Name() {
			case "qqbot", "dingtalk":
				hasPoller = true
			}
		}
		if hasPoller {
			chans := make([]map[string]any, 0, len(b.channels)+len(b.broken))
			names := make([]string, 0, len(b.channels))
			for k := range b.channels {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				item := map[string]any{
					"channel":     name,
					"reply_ready": false,
					"active":      false,
				}
				if e, ok := b.lastConnErr[name]; ok {
					item["last_error"] = e
				} else if e, ok := b.lastErr[name]; ok {
					item["last_error"] = e
				}
				chans = append(chans, item)
			}
			brokenNames := make([]string, 0, len(b.broken))
			for k := range b.broken {
				brokenNames = append(brokenNames, k)
			}
			sort.Strings(brokenNames)
			for _, name := range brokenNames {
				chans = append(chans, map[string]any{
					"channel":     name,
					"reply_ready": false,
					"active":      false,
					"error":       b.broken[name],
				})
			}
			return map[string]any{
				"running":  false,
				"channels": chans,
				"pending":  len(b.pending),
				"sessions": b.store.Describe(),
				"path":     b.store.pathForLog(),
			}
		}
	}

	names := make([]string, 0, len(b.channels))
	for k := range b.channels {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		ch := b.channels[name]
		item := map[string]any{
			"channel":     name,
			"reply_ready": ch.Outbound() != nil,
			"active":      true,
		}
		if e, ok := b.lastConnErr[name]; ok {
			item["last_error"] = e
		} else if e, ok := b.lastErr[name]; ok {
			item["last_error"] = e
		}
		chans = append(chans, item)
	}
	brokenNames := make([]string, 0, len(b.broken))
	for k := range b.broken {
		brokenNames = append(brokenNames, k)
	}
	sort.Strings(brokenNames)
	for _, name := range brokenNames {
		chans = append(chans, map[string]any{
			"channel":     name,
			"reply_ready": false,
			"active":      false,
			"error":       b.broken[name],
		})
	}

	return map[string]any{
		"running":  b.running,
		"channels": chans,
		"pending":  len(b.pending),
		"sessions": b.store.Describe(),
		// 存储路径便于确认「映射写哪去了」，与 /api/security 的 path 一致。
		"path": b.store.pathForLog(),
	}
}

// ---- 纯函数（便于测试） ----

// collectNewAssistantText 收集 baseMsgID 之后所有 assistant 消息的文本。
//
// 只取 assistant 角色：user 是回显（用户自己说的话），tool 是工具结果，
// 都不该发给用户。多个 assistant 消息拼起来，因为一轮里模型可能先思考
// 一大段再给结论，中间有工具往返。
func collectNewAssistantText(msgs []crushapi.Message, baseMsgID string) string {
	// 找到边界位置；找不到（消息被压缩掉了）就从头开始。
	start := 0
	if baseMsgID != "" {
		for i, m := range msgs {
			if m.ID == baseMsgID {
				start = i + 1
				break
			}
		}
	}
	// 只留最近一段，避免超出 IM 长度限制。
	if len(msgs)-start > imHistoryWindow {
		start = len(msgs) - imHistoryWindow
	}

	var sb strings.Builder
	for _, m := range msgs[start:] {
		if m.Role != "assistant" {
			continue
		}
		text := messageText(m)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(text)
	}
	return sb.String()
}

// truncateRunes 按字符（不是字节）截断，避免切断 UTF-8 多字节字符。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// shortPeer 把对端 id 缩成可读的短标签，用于会话标题。
//
// 保留首尾各 4 个字符：Peer 是全量 id（可能 30+ 字符），标题里塞全量没意义，
// 但完全不显示又无法在 TUI 里区分是谁。
func shortPeer(peer string) string {
	if len(peer) <= 12 {
		return peer
	}
	return peer[:4] + "…" + peer[len(peer)-4:]
}
