package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"ccrush/internal/crushapi"
	"ccrush/internal/schedule"
)

// 自动化任务的投递层：到点了，把任务里的 prompt 投进目标工作区的某个会话。
//
// 为什么投递要自己把权限切成 yolo（而不是复用 hub 的免批）：hub 的自动放行只订阅
// **当前**工作区的 SSE，而任务可能绑在另一个目录上——那条工作区的审批卡根本不会
// 流到 hub，更没人点，agent 就永久挂在等审批上。yolo 是让引擎自己跳过审批，
// 与有没有客户端在看无关，正好契合「无人值守」。风险面与面板里手敲一句让它
// 直接执行完全一致，用户明确接受这一点。
//
// yolo 必须能干净地还回去，所以做成按 wsID 计数的持有：一次投递借一份，
// 该轮跑完（会话空闲 / 超时）后归还，全部归还时才恢复投递前的原始档位。
// 中途任何失败路径都要归还，否则工作区会被永久留在 yolo。

// scheduledTurnTimeout 是一场定时任务轮次的看门狗上限。
// 无人值守的 agent 可能跑很久（装依赖、改多个文件），给足但有限的窗口，
// 到点就归还权限——宁可提前恢复，也不要把它永久留在 yolo。
const scheduledTurnTimeout = 30 * time.Minute

// yoloHold 是一个工作区上「为定时任务临时借来的 yolo」。
type yoloHold struct {
	origMode string // 投递前引擎报告的档位，归还时写回
	inflight int    // 还在跑的投递数，归零才真正恢复
}

// scheduleRunner 持有调度器，并管理 yolo 借还的并发状态。
//
// 与 app 分开放，是为了让「投递」这件事的锁状态独立于 hub/state 的 mu，
// 免得一轮几十分钟的等待长时间占着全局锁。
type scheduleRunner struct {
	app *app

	mu    sync.Mutex
	holds map[string]*yoloHold // key: wsID
	// 自动化任务投递出来的会话：这些会话没有前端 WS 连接，模型 AskUserQuestion
	// 时 question 卡片没人能点，会永久挂住整轮。hub 收到 question 事件时查这个
	// 集合，命中就自动作答（无人值守），不往前端发卡。
	scheduled map[string]string // sid → wsID
}

func newScheduleRunner(a *app) *scheduleRunner {
	return &scheduleRunner{app: a, holds: map[string]*yoloHold{}, scheduled: map[string]string{}}
}

// isScheduled 报告一个会话是否由自动化任务驱动，并带回它的工作区 id。
func (sr *scheduleRunner) isScheduled(sid string) (string, bool) {
	if sr == nil {
		return "", false
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	wsID, ok := sr.scheduled[sid]
	return wsID, ok
}

func (sr *scheduleRunner) track(sid, wsID string) {
	sr.mu.Lock()
	sr.scheduled[sid] = wsID
	sr.mu.Unlock()
}

func (sr *scheduleRunner) untrack(sid string) {
	sr.mu.Lock()
	delete(sr.scheduled, sid)
	sr.mu.Unlock()
}

// deliver 实现 schedule.DeliverFunc：把一条任务投进它的工作区/会话。
//
// 返回实际投递到的会话 id（新建时就是新建的那个），供 runner 回填 new-reuse。
// 这里是 runner 唯一的回调点，**必须自己兜住 panic**：runner 侧没有 recover，
// 一条脏数据引发的 panic 会击穿整个调度循环，表现成「以后再也不跑任何任务」
// ——正是 hub.go 里点过名的那类故障。
func (sr *scheduleRunner) deliver(ctx context.Context, t schedule.Task, fire time.Time) (convID string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("投递任务 %s 时发生异常：%v", t.ID, r)
		}
	}()

	wsID, err := sr.resolveWorkspace(ctx, t.Workspace)
	if err != nil {
		return "", maybeTransient(err)
	}

	// 借 yolo：首次捕获原始档位并切到 yolo，同工作区并发任务共用一份持有。
	release, err := sr.acquireYolo(ctx, wsID)
	if err != nil {
		return "", maybeTransient(err)
	}

	sid, err := sr.sessionFor(ctx, wsID, t, fire)
	if err != nil {
		release()
		return "", maybeTransient(err)
	}

	// 登记为自动化会话：模型 AskUserQuestion 时 hub 会自动作答，不弹卡挂死。
	// SendMessage 失败要撤销，避免下一次投递复用同一 sid 时留下陈旧标记。
	sr.track(sid, wsID)

	// SendMessage 是 202 异步发起，不等 agent 跑完——与 im_bridge 同一套。
	if err := sr.app.crush.SendMessage(ctx, wsID, crushapi.AgentMessage{
		SessionID: sid,
		Prompt:    t.Prompt,
	}); err != nil {
		sr.untrack(sid)
		release()
		return sid, maybeTransient(fmt.Errorf("发起任务失败: %w", err))
	}

	// 投出去了：开一个后台看守，等这一轮跑完再归还 yolo。
	// 用 detached ctx（不随本次 HTTP/tick 取消），但受看门狗上限约束。
	go sr.watchTurn(wsID, sid, release)
	return sid, nil
}

// maybeTransient 把「引擎此刻不可达」的失败标成 schedule.ErrTransientDelivery，
// 让 runner 跳过记账、下一轮原样重试；其它错误（工作区被删、指定对话已不存在等
// 永久性失败）原样返回，照常记一笔并推进，避免每 30 秒刷一次注定失败的投递。
//
// 判据只有一个：底层是不是 crushapi 的连接级失败 ErrUnavailable。服务刚重启、
// 引擎子进程还没起来的那几十秒正落在这里——此时若不区分，once 任务会在一个没人
// 能补救的窗口里被静默判死。
func maybeTransient(err error) error {
	if err != nil && errors.Is(err, crushapi.ErrUnavailable) {
		return fmt.Errorf("%w: %w", schedule.ErrTransientDelivery, err)
	}
	return err
}


// resolveWorkspace 按 path 在工作区列表里找回 wsID；找不到就针对这一个 path
// 补一次 claim 再找。整表 re-claim 只在启动、服务面板 start/reload、添加
// 工作区三个时刻做，救不了「单个 path 掉出去」的情况，也不该在定时任务
// 投递时被反复触发。
func (sr *scheduleRunner) resolveWorkspace(ctx context.Context, path string) (string, error) {
	list, err := sr.app.crush.ListWorkspaces(ctx)
	if err != nil {
		return "", fmt.Errorf("取工作区列表失败：%w", err)
	}
	if ws, ok := pickWorkspace(list, []string{path}); ok {
		return ws.ID, nil
	}
	// 补认领：CreateWorkspace 按 path 幂等，成功直接返回带 id 的工作区。
	ws, cerr := sr.app.crush.CreateWorkspace(ctx, path, claimClientID)
	if cerr != nil {
		return "", fmt.Errorf("工作区 %s 未挂载且补认领失败：%w", path, cerr)
	}
	return ws.ID, nil
}

// sessionFor 按投递目标取/建会话。
//   - conversation：用存下来的会话 id，先 GetSession 验一次（引擎重启后 id 可能
//     已失效），失效就报错——这条是用户显式指定的对话，不能擅自换个新建的。
//   - new-reuse：有历史 id 且仍有效就复用，否则新建。
//   - new-each：每次都新建（标题带触发时间）。
func (sr *scheduleRunner) sessionFor(ctx context.Context, wsID string, t schedule.Task, fire time.Time) (string, error) {
	switch t.Target.Kind {
	case schedule.TargetConversation:
		sid := t.Target.ConversationID
		if _, err := sr.app.crush.GetSession(ctx, wsID, sid); err != nil {
			return "", fmt.Errorf("指定的对话已不存在（可能被删除或引擎重启）：%s", sid)
		}
		return sid, nil

	case schedule.TargetNewReuse:
		if sid := t.Target.ConversationID; sid != "" {
			if _, err := sr.app.crush.GetSession(ctx, wsID, sid); err == nil {
				return sid, nil
			}
			// 失效了就重建（不报错：new-reuse 的语义是「有这么个固定对话」，
			// 引擎重启让 id 变了是常态，重建一个继续用才对得上「复用」的意图）。
		}
		return sr.newSessionTitle(ctx, wsID, fmt.Sprintf("定时 · %s", t.Name))

	case schedule.TargetNewEach:
		// 每次都新建：标题带上计划触发时刻，方便用户在对话列表里分辨是哪一次。
		return sr.newSessionTitle(ctx, wsID, fmt.Sprintf("定时 · %s · %s", t.Name, fire.Format("01-02 15:04")))

	default:
		return "", fmt.Errorf("未知的投递目标：%q", t.Target.Kind)
	}
}

func (sr *scheduleRunner) newSessionTitle(ctx context.Context, wsID, title string) (string, error) {
	sess, err := sr.app.crush.CreateSession(ctx, wsID, title)
	if err != nil {
		return "", fmt.Errorf("建会话失败：%w", err)
	}
	return sess.ID, nil
}

// acquireYolo 把一个工作区切到 yolo（首次），返回归还函数（可安全多次调用）。
//
// 原始档位只记第一次借到时引擎报告的 mode；归还者计数归零时写回它。
// 引擎重启会把权限重置回 normal，所以进程崩溃也不会把 yolo 留盘。
func (sr *scheduleRunner) acquireYolo(ctx context.Context, wsID string) (func(), error) {
	sr.mu.Lock()
	hold := sr.holds[wsID]
	if hold == nil {
		orig, err := sr.app.crush.GetPermissionMode(ctx, wsID)
		if err != nil {
			orig = "normal" // 读不到就按 normal 处理（引擎默认值），别因此拒绝投递
		}
		hold = &yoloHold{origMode: orig}
		sr.holds[wsID] = hold
	}
	first := hold.inflight == 0
	hold.inflight++
	sr.mu.Unlock()

	if first {
		if err := sr.app.crush.SetPermissionMode(ctx, wsID, "yolo"); err != nil {
			// 撤销这次计数，别让一个没切成功的持有挂着。
			sr.mu.Lock()
			if h := sr.holds[wsID]; h != nil {
				h.inflight--
				if h.inflight <= 0 {
					delete(sr.holds, wsID)
				}
			}
			sr.mu.Unlock()
			return nil, fmt.Errorf("切换为自动批准失败：%w", err)
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() { sr.releaseYolo(wsID) })
	}, nil
}

func (sr *scheduleRunner) releaseYolo(wsID string) {
	sr.mu.Lock()
	hold := sr.holds[wsID]
	if hold == nil {
		sr.mu.Unlock()
		return
	}
	hold.inflight--
	if hold.inflight > 0 {
		sr.mu.Unlock()
		return
	}
	orig := hold.origMode
	delete(sr.holds, wsID)
	sr.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sr.app.crush.SetPermissionMode(ctx, wsID, orig); err != nil {
		log.Printf("定时任务：恢复工作区 %s 权限为 %s 失败：%v", wsID, orig, err)
	}
}

// watchTurn 轮询这一轮是否跑完（会话不再 busy），跑完就归还 yolo。
//
// 关键：不能一看空闲就归还。SendMessage 只是 202 异步发起，引擎把它标成 busy
// 有几百毫秒延迟——第一拍若读到「还空闲」其实是「还没开始」，此刻归还 yolo 会让
// 随后到来的工具审批重新弹卡、没人点而挂死。所以要求先观察到过 busy，或者过了
// 一段起步宽限期仍没 busy（说明这轮要么秒完、要么没起 agent），才认定结束。
// 到 scheduledTurnTimeout 仍未结束就提前归还——权限不能无限期借出去。
func (sr *scheduleRunner) watchTurn(wsID, sid string, release func()) {
	defer release()
	defer sr.untrack(sid) // 这一轮结束，恢复成普通会话（后续手动提问要能弹卡）

	const (
		interval  = 3 * time.Second
		grace     = 30 * time.Second // 起步宽限：给引擎时间把 busy 立起来
		deadlineT = scheduledTurnTimeout
	)
	start := time.Now()
	sawBusy := false

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		if time.Since(start) > deadlineT {
			log.Printf("定时任务：会话 %s 超过 %s 仍未结束，提前恢复权限", sid, deadlineT)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		sess, err := sr.app.crush.GetSession(ctx, wsID, sid)
		cancel()
		if err != nil {
			// 会话取不到（被删/引擎重启）：本轮无法再判定，结束等待。
			return
		}
		if sess.IsBusy {
			sawBusy = true
			continue
		}
		// 空闲：只有「已经忙过」或「过了起步宽限」才认定跑完。
		if sawBusy || time.Since(start) > grace {
			return
		}
	}
}
