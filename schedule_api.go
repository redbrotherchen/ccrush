package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ccrush/internal/schedule"
)

// /api/schedules —— 自动化任务的 HTTP 层。
//
// 数据层（schedule.Store）与调度（schedule.Runner）在 schedule_run.go；这里只做
// 校验、乐观并发、以及把投递动作接到 runner 上。契约与前端 useScheduleStore 对齐：
//   GET    /api/schedules              列表 + limits
//   POST   /api/schedules              新建
//   PATCH  /api/schedules              修改（带 expected_updated_at 则做乐观并发）
//   DELETE /api/schedules?id=          删除
//   POST   /api/schedules/action       pause / resume / run
//   GET    /api/schedules/deliveries?id=  投递记录（新的在前）

// scheduleReq 是创建/修改任务的请求体。
type scheduleReq struct {
	ID                string          `json:"id"`
	Name              string          `json:"name"`
	Prompt            string          `json:"prompt"`
	Target            schedule.Target `json:"target"`
	Workspace         string          `json:"workspace"`
	Rule              schedule.Rule   `json:"rule"`
	ExpectedUpdatedAt string          `json:"expected_updated_at,omitempty"`
}

func (a *app) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if a.schedStore == nil {
		writeErr(w, "自动化任务未启用", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.listSchedules(w)
	case http.MethodPost:
		// POST 本来就表示「新建」，但老 WebView 发不出 PATCH 的请求体（见
		// lib/runtime.ts 的 degradeUnsupportedMethod），而 PATCH 才是「更新」。
		// 两者语义不同、不能混用，所以更新的降级路径用 `?op=update` 显式声明意图：
		// 无标记仍按新建处理，老客户端的行为不受影响。
		if r.URL.Query().Get("op") == "update" {
			a.updateSchedule(w, r)
			return
		}
		a.createSchedule(w, r)
	case http.MethodPatch:
		a.updateSchedule(w, r)
	case http.MethodDelete:
		a.deleteSchedule(w, r)
	default:
		writeErr(w, "只支持 GET/POST/PATCH/DELETE", http.StatusMethodNotAllowed)
	}
}

func (a *app) listSchedules(w http.ResponseWriter) {
	writeJSON(w, map[string]any{
		"tasks": a.schedStore.List(),
		"limits": map[string]any{
			"min_gap_seconds": int(schedule.MinDeliveryGap / time.Second),
			"max_deliveries":  schedule.MaxDeliveries,
		},
	})
}

func (a *app) createSchedule(w http.ResponseWriter, r *http.Request) {
	var req scheduleReq
	if err := decodeScheduleBody(w, r, &req); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	task, code, err := a.buildSchedule(req, nil)
	if err != nil {
		writeErr(w, err.Error(), code)
		return
	}
	created, err := a.schedStore.Create(task)
	if err != nil {
		// 达到条数上限是「你不能再建了」，不是服务器出错。
		code := http.StatusInternalServerError
		if errors.Is(err, schedule.ErrTooMany) {
			code = http.StatusBadRequest
		}
		writeErr(w, err.Error(), code)
		return
	}
	a.broadcastSchedulesChanged()
	writeJSON(w, created)
}

func (a *app) updateSchedule(w http.ResponseWriter, r *http.Request) {
	var req scheduleReq
	if err := decodeScheduleBody(w, r, &req); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeErr(w, "缺少任务 id", http.StatusBadRequest)
		return
	}
	prev, ok := a.schedStore.Get(req.ID)
	if !ok {
		writeErr(w, schedule.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	// 乐观并发：界面带的是它读到的那一版；对不上说明这条任务在别处被改过，
	// 直接覆盖会把对方的修改静默抹掉。
	if req.ExpectedUpdatedAt != "" && !sameInstant(req.ExpectedUpdatedAt, prev.UpdatedAt) {
		writeErr(w, "这条任务已被修改，请刷新后重试", http.StatusConflict)
		return
	}
	updated, code, err := a.buildSchedule(req, &prev)
	if err != nil {
		writeErr(w, err.Error(), code)
		return
	}
	saved, err := a.schedStore.Update(req.ID, func(t *schedule.Task) error {
		t.Name = updated.Name
		t.Prompt = updated.Prompt
		t.Target = updated.Target
		t.Workspace = updated.Workspace
		t.Rule = updated.Rule
		t.NextRun = updated.NextRun
		// 改了规则就重新激活：已结束的任务说明旧规则跑完了，新规则要能跑。
		if t.Status == schedule.StatusEnded {
			t.Status = schedule.StatusActive
		}
		// 暂停中的任务只换规则，不偷偷恢复（NextRun 已按新规则算好）。
		t.LastError = ""
		return nil
	})
	if err != nil {
		writeErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a.broadcastSchedulesChanged()
	writeJSON(w, saved)
}

func (a *app) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, "缺少任务 id", http.StatusBadRequest)
		return
	}
	if _, err := a.schedStore.Delete(id); err != nil {
		// Delete 目前只会返回 ErrNotFound；真出 I/O 错也当作取不到该任务回 404，
		// 免得把磁盘细节泄漏到界面。
		writeErr(w, err.Error(), http.StatusNotFound)
		return
	}
	a.broadcastSchedulesChanged()
	writeJSON(w, map[string]any{"ok": true})
}

func (a *app) handleScheduleAction(w http.ResponseWriter, r *http.Request) {
	if a.schedStore == nil {
		writeErr(w, "自动化任务未启用", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, "只支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	if err := decodeScheduleBody(w, r, &req); err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, ok := a.schedStore.Get(req.ID); !ok {
		writeErr(w, schedule.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	switch req.Action {
	case "pause":
		t, err := a.schedStore.Update(req.ID, func(t *schedule.Task) error {
			t.Status = schedule.StatusPaused
			return nil
		})
		if err != nil {
			writeErr(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.broadcastSchedulesChanged()
		writeJSON(w, t)
	case "resume":
		var noFuture bool
		t, err := a.schedStore.Update(req.ID, func(t *schedule.Task) error {
			if t.Status == schedule.StatusActive && t.NextRun != nil {
				return nil
			}
			next, ok := t.Rule.Next(time.Now())
			if !ok {
				noFuture = true
				return errors.New("这条规则已经没有下一次发生时间")
			}
			t.Status = schedule.StatusActive
			t.NextRun = &next
			return nil
		})
		if err != nil {
			code := http.StatusInternalServerError
			if noFuture {
				code = http.StatusBadRequest
			}
			writeErr(w, err.Error(), code)
			return
		}
		a.broadcastSchedulesChanged()
		writeJSON(w, t)
	case "run":
		if a.sched == nil {
			writeErr(w, "调度器未启动", http.StatusServiceUnavailable)
			return
		}
		// 投递要起会话、发消息，不能挂在 HTTP 请求上等——立刻返回，
		// 结果落在任务的投递记录里（界面刷新列表就能看到）。
		go func() {
			if err := a.sched.RunNow(context.Background(), req.ID); err != nil {
				// 刚投过（最小间隔）是预期内的「太频繁」，不当错误刷屏。
				if !errors.Is(err, schedule.ErrTooSoon) && !errors.Is(err, schedule.ErrNotFound) {
					log.Printf("立即执行任务 %s 失败: %v", req.ID, err)
				}
			}
			a.broadcastSchedulesChanged()
		}()
		writeJSON(w, map[string]any{"ok": true, "accepted": true})
	default:
		writeErr(w, "未知操作: "+req.Action, http.StatusBadRequest)
	}
}

func (a *app) handleScheduleDeliveries(w http.ResponseWriter, r *http.Request) {
	if a.schedStore == nil {
		writeErr(w, "自动化任务未启用", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, "只支持 GET", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	t, ok := a.schedStore.Get(id)
	if !ok {
		writeErr(w, schedule.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	// 新的在前（界面按「最近一次」读），但内部存储保持追加顺序便于裁剪。
	out := make([]schedule.Delivery, 0, len(t.Deliveries))
	for i := len(t.Deliveries) - 1; i >= 0; i-- {
		out = append(out, t.Deliveries[i])
	}
	writeJSON(w, map[string]any{"deliveries": out})
}

// buildSchedule 校验并补齐一条任务（prev 为 nil 表示新建）。
// 第二返回值是给 HTTP 的状态码：工作区没授权是 403，其余校验失败都是 400。
func (a *app) buildSchedule(req scheduleReq, prev *schedule.Task) (schedule.Task, int, error) {
	task := schedule.Task{}
	if prev != nil {
		task = prev.Clone()
	}
	task.Name = strings.TrimSpace(req.Name)
	task.Prompt = strings.TrimSpace(req.Prompt)
	// 目标：new-reuse 已绑过对话的（界面只改名字/规则时不回传 id）要保留。
	target := schedule.Target{Kind: req.Target.Kind, ConversationID: strings.TrimSpace(req.Target.ConversationID)}
	if req.Target.Kind == schedule.TargetNewReuse && target.ConversationID == "" &&
		prev != nil && prev.Target.Kind == schedule.TargetNewReuse {
		target.ConversationID = prev.Target.ConversationID
	}
	if req.Target.Kind == schedule.TargetNewEach {
		target.ConversationID = ""
	}
	task.Target = target
	task.Rule = req.Rule
	if err := task.Validate(); err != nil {
		return task, http.StatusBadRequest, err
	}

	abs, err := a.normalizeWorkspace(req.Workspace)
	if err != nil {
		return task, http.StatusBadRequest, err
	}
	if !a.workspaceAuthorized(abs) {
		return task, http.StatusForbidden, errors.New("该目录未授权给 ccrush，无法作为任务工作区")
	}
	task.Workspace = abs

	// 规则必须有未来发生时间：一次性任务填过去的时间等于「保存即触发」，
	// 用户通常不是这个意思。
	next, ok := req.Rule.Next(time.Now())
	if !ok {
		return task, http.StatusBadRequest, errors.New("这条规则没有下一次发生时间（仅一次任务的时间要在将来）")
	}
	task.NextRun = &next
	if prev == nil {
		task.Status = schedule.StatusActive
	}
	return task, http.StatusOK, nil
}

// normalizeWorkspace 把工作区路径规范化成绝对路径，并做基本存在性检查。
// 这是 ccrush 版的 project.Validate：没有独立的项目根概念，只保证「是个目录」。
func (a *app) normalizeWorkspace(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("请选择关联工作区")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", errors.New("工作区目录不存在")
	}
	return abs, nil
}

// workspaceAuthorized 报告 abs 是否落在某个已授权目录之内（含其本身）。
// 与 hub 的目录围栏同一套判据：授权目录本身及其子路径都算。
func (a *app) workspaceAuthorized(abs string) bool {
	for _, d := range a.authorizedDirs() {
		if abs == d || strings.HasPrefix(abs, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// sameInstant 报告客户端带回的时间戳是否就是这一版（乐观并发用）。
// 比解析后的时刻而不是字符串：Z 与 +00:00、纳秒小数、末尾空格都会让字符串比较
// 把「同一版」误判成「改过了」，用户看到「请刷新后重试」而其实什么都没变。
func sameInstant(raw string, at time.Time) bool {
	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return got.Equal(at)
}

func decodeScheduleBody(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v)
}

// broadcastSchedulesChanged 让打开着面板的其它标签页/设备刷新任务列表。
// 复用系统通道；hub 为 nil（单测里常见）时静默跳过。
func (a *app) broadcastSchedulesChanged() {
	if a.hub == nil {
		return
	}
	a.hub.broadcastSys("schedules.changed", nil)
}
