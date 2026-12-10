// 「设置 → 部署」里那块「服务管理」：查询状态、启动/停止/重启/重载。
//
// 【唯一实现原则】分工是两半，各自只有一份，不重叠：
//   - pid 文件、进程身份校验、起停进程：只在 cmd/common 里。Go 侧一律通过
//     调用 cmd/main 的 start|stop|restart|reload|status 来驱动，绝不自己
//     spawn/kill。两边各写一套就会互相覆盖 pid 文件，应用中心看到的状态立刻
//     错乱（见项目记忆里那条定论）。
//   - 工作区 claim：只在 Go 侧（workspace_claim.go）。crush 的 workspace 是
//     "客户端持有的"登记，谁能连上谁负责重新登记；cmd/main 只管起停进程，
//     起完由本进程 reclaimWorkspaces 把授权清单里的目录认回来。
//
// 【安全红线】二进制与脚本路径全部由固定规则推导，**绝不接受前端传路径或
// PID**，否则等于给 web 开了任意进程控制。只用 exec.Command(绝对路径, argv...)
// 数组形式，不拼 shell 字符串。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// serviceAction 是允许执行的动作，白名单之外一律拒绝。
//
// start/stop 走的是 cmd/main 的 **crush-start / crush-stop**，不是整体的
// start/stop：调用这些接口的是 ccrush 自己的 HTTP 处理器，整体 stop 会把它
// 一起杀掉，于是「停止」之后页面再也发不出「启动」，用户只能去应用中心重启
// 整个应用。面板管的是 crush 引擎，整体启停留给应用中心。
//
// restart 会重启 ccrush 自己（页面短暂断开），这是它和 reload 的区别。
var serviceAction = map[string]string{
	"start":   "crush-start",
	"stop":    "crush-stop",
	"restart": "restart",
	"reload":  "reload",
}

// scriptMain 定位生命周期脚本 cmd/main。
//
// 首选 CCRUSH_MAIN_SCRIPT：由 cmd/common 在拉起 ccrush 时注入，是**唯一可靠**
// 的来源。安装后 cmd/ 并不在 TRIM_APPDEST 里——框架把它放在自己管理的目录
// （不同版本可能在 @appmeta、或根目录），实测 `/vol2/@appcenter/ccrush/` 下
// 只有 config/ server/ ui/ share/，没有 cmd/。所以任何「从 TRIM_APPDEST 或
// 可执行文件反推」的写法在真机上都会失败。
//
// 反推只作为开发期兜底（本地 sim 环境里 cmd/ 和 app/ 是兄弟目录）。
func (a *app) scriptMain() (string, error) {
	if v := strings.TrimSpace(os.Getenv("CCRUSH_MAIN_SCRIPT")); v != "" {
		if _, err := os.Stat(v); err == nil {
			return v, nil
		}
	}
	var cands []string
	if dest := strings.TrimSpace(os.Getenv("TRIM_APPDEST")); dest != "" {
		cands = append(cands,
			filepath.Join(filepath.Dir(dest), "cmd", "main"),
			filepath.Join(dest, "cmd", "main"),
		)
	}
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(exe))), "cmd", "main"))
	}
	for _, p := range cands {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	tried := strings.Join(cands, "、")
	if tried == "" {
		tried = "（没有候选路径）"
	}
	return "", errors.New("找不到生命周期脚本 cmd/main（CCRUSH_MAIN_SCRIPT 未注入，反推候选：" + tried + "）")
}

// pkgVarDir 返回 TRIM_PKGVAR（pid 与日志所在），拿不到就退回 state 目录。
func (a *app) pkgVarDir() string {
	if v := strings.TrimSpace(os.Getenv("TRIM_PKGVAR")); v != "" {
		return v
	}
	return a.data
}

// procInfo 是状态里描述单个进程的形状。
type procInfo struct {
	Name    string `json:"name"`
	PID     int    `json:"pid"`
	Running bool   `json:"running"`
}

// serviceStatus 汇总两个进程与端口健康。
//
// Managed 表示「这两个进程由本应用的包生命周期脚本托管」——也就是真机上
// （fnOS 的 fpk 安装形态）。普通 PC 上 ccrush 往往是 systemd 或终端手动起的，
// 没有 cmd/main，此时 managed=false：**状态仍然有意义**（能看出 crush 在不在
// 跑），但**按钮必须禁用**，因为点下去只会得到「找不到生命周期脚本」。
//
// 早先把这一整块挂在「设置 → CLI」页尾，于是 PC 用户点开 CLI 页就撞上这个
// 报错——那正是这次要修的问题。
type serviceStatus struct {
	Managed   bool       `json:"managed"`
	Running   bool       `json:"running"`
	Procs     []procInfo `json:"procs"`
	CrushURL  string     `json:"crush_url"`
	WebPort   int        `json:"web_port"`
	CrushPort int        `json:"crush_port"`
	CrushOK   bool       `json:"crush_ok"`
	WebOK     bool       `json:"web_ok"`
	LogDir    string     `json:"log_dir"`
	Action    string     `json:"action,omitempty"`
	Output    string     `json:"output,omitempty"`
}

// readPID 读 pid 文件。读不到或不是数字都返回 0。
func readPID(dir, name string) int {
	raw, err := os.ReadFile(filepath.Join(dir, "pid", name+".pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// pidAlive 只做 kill -0 级别的存活判断。
//
// 必须用 syscall.Kill(pid, 0)：os.Process.Signal(nil) 传 nil 信号是不合法的，
// 会直接返回错误，导致进程明明活着却被报成 false。
//
// 身份校验（是不是本应用的进程）由 cmd/main 的 status 负责——这里只是把
// pid 文件里的事实读出来给界面看，不作为「运行中」的最终判定。
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// runMain 执行一次 cmd/main 的动作，返回合并输出。
//
// ctx 带超时：启动要等两个进程健康（crush ~3s + ccrush），60 秒足够；
// 超时则杀掉子进程，避免界面一直转圈。
func (a *app) runMain(ctx context.Context, action string) (string, error) {
	script, err := a.scriptMain()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, action)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if ctx.Err() == context.DeadlineExceeded {
		return text, errors.New("操作超时（120 秒）：服务可能卡在启动，请查看日志")
	}
	return text, err
}

// handleServiceStatus 汇报两个进程与两个端口的健康。
//
// 以 cmd/main status 的退出码为准（0=两个都活，3=未运行），pid 文件只用来
// 显示具体 pid——这是「唯一实现」原则的落点。
func (a *app) handleServiceStatus(w http.ResponseWriter, r *http.Request) {
	st := a.collectStatus(r.Context())
	writeJSON(w, st)
}

func (a *app) collectStatus(ctx context.Context) serviceStatus {
	pv := a.pkgVarDir()
	st := serviceStatus{
		Procs:     []procInfo{},
		LogDir:    filepath.Join(pv, "logs"),
		WebPort:   webPortHint(),
		CrushPort: a.crushPortHint(),
	}
	// managed 的判据就是脚本找不找得到：找得到才谈得上「由包托管」。
	// 这里只 stat 一次，不执行脚本——status 接口必须廉价。
	if _, err := a.scriptMain(); err == nil {
		st.Managed = true
	}
	for _, name := range []string{"crush", "ccrush"} {
		pid := readPID(pv, name)
		st.Procs = append(st.Procs, procInfo{Name: name, PID: pid, Running: pidAlive(pid)})
	}
	// 端口探测比 pid 更接近用户感知：进程活着但没监听 = 用不了。
	//
	// 两次探测并行发出：串行时最坏要 3 秒（两个 1.5s 都超时），而状态是轮询的，
	// 串起来会把整页拖成「点了没反应」的观感。
	crushURL := "http://127.0.0.1:" + strconv.Itoa(st.CrushPort) + "/v1/health"
	webURL := "http://127.0.0.1:" + strconv.Itoa(st.WebPort) + "/api/health"
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		st.CrushOK = probeHTTP(ctx, crushURL, 1500*time.Millisecond)
	}()
	go func() {
		defer wg.Done()
		st.WebOK = probeHTTP(ctx, webURL, 1500*time.Millisecond)
	}()
	wg.Wait()
	st.CrushURL = "http://127.0.0.1:" + strconv.Itoa(st.CrushPort)
	st.Running = st.CrushOK && st.WebOK
	return st
}

// healthClient 是探测专用的客户端：**必须带超时**。
//
// 以前用 http.DefaultClient（无超时），全靠 ctx 兜底：上游接了连接却永不回包
// 时（进程卡在端口上就是这样），没有客户端超时就只能等 ctx；调用方若传了
// context.Background()，那个请求会永远挂着，连接和 goroutine 都不释放。
var healthClient = &http.Client{Timeout: 3 * time.Second}

// probeHTTP 用 GET 探一次健康端点。
func probeHTTP(ctx context.Context, url string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := healthClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// handleServiceAction 执行 start|stop|restart|reload。
//
// 路径形如 POST /api/service/start；动作名走白名单，其余 404。
func (a *app) handleServiceAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/service/")
	script, ok := serviceAction[action]
	if !ok {
		writeErr(w, "不支持的操作："+action, http.StatusNotFound)
		return
	}
	// 没有生命周期脚本就**不要假装执行**：runMain 会以「找不到 cmd/main」失败，
	// 前端只会看到一句没头没尾的错误。这里明确说清「这台机器上进程不归我管」，
	// 并给出真正能用的那条命令。
	if _, err := a.scriptMain(); err != nil {
		writeJSONStatus(w, map[string]any{
			"error": "当前不是 fnOS 应用包部署：crush 与 ccrush 由系统服务托管，面板无法启停。" +
				"请在终端执行 systemctl --user restart crush-server.service，" +
				"或手动重启对应进程。",
			"action": action,
			"status": a.collectStatus(r.Context()),
		}, http.StatusConflict)
		return
	}
	out, err := a.runMain(r.Context(), script)
	// crush 刚被重启/拉起，注册表是空的：立刻补一次 claim，别等用户点开工作区
	// 才发现 404。这是「按需协商」而不是轮询——动作刚发生、状态确实为空，
	// 属于真正需要的那一刻。
	//
	// stop / restart 不做：stop 之后本就不该有工作区，restart 会把本进程一起
	// 换掉，新进程启动时读列表为空会自己补。cmd/main 的 start/stop/status
	// 一律不碰 claim。
	if err == nil && (action == "reload" || action == "start") {
		a.reclaimWorkspaces(r.Context())
	}
	// 无论成功失败都刷新一次状态：失败时用户更需要看到「现在到底什么状态」。
	st := a.collectStatus(r.Context())
	st.Action = action
	st.Output = out
	if err != nil {
		msg := "操作失败：" + err.Error()
		if out != "" {
			msg += "\n" + out
		}
		writeJSONStatus(w, map[string]any{
			"error":  msg,
			"action": action,
			"output": out,
			"status": st,
		}, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"action": action, "output": out, "status": st})
}

// writeJSONStatus 与 writeJSON 相同，但能指定状态码（失败时前端要看错误）。
func writeJSONStatus(w http.ResponseWriter, v any, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// handleServiceLogs 返回最新 N 行日志（默认 200，最多 2000）。
//
// 只读 pid 目录旁边的两个固定日志文件，名字走白名单，不接受任意路径。
func (a *app) handleServiceLogs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		name = "ccrush"
	}
	if name != "ccrush" && name != "crush" {
		writeErr(w, "name 只能是 ccrush 或 crush", http.StatusBadRequest)
		return
	}
	lines := 200
	if v := r.URL.Query().Get("lines"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			lines = n
		}
	}
	if lines > 2000 {
		lines = 2000
	}
	path := filepath.Join(a.pkgVarDir(), "logs", name+".log")
	data, err := os.ReadFile(path)
	if err != nil {
		writeJSON(w, map[string]any{"name": name, "path": path, "lines": []string{}, "error": err.Error()})
		return
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	writeJSON(w, map[string]any{"name": name, "path": path, "lines": all})
}

// webPortHint / crushPortHint 给出端口，仅用于状态展示与探测。
//
// 优先级：环境变量（包生命周期脚本注入，真机上最可靠）→ **本进程实际用的端口**
// → 包的默认值。
//
// 第二步是普通 PC 上必须的：那边 CCRUSH_* 一个都没有，ccrush 常跑在 8090、
// crush 在 18730。只看默认值会把两个探测全打成「未运行」，而进程其实好好的
// ——状态页最不该说谎的地方就是这一行。
func webPortHint() int {
	if v := strings.TrimSpace(os.Getenv("CCRUSH_WEB_PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	if n := portOfAddr(*flagBind); n > 0 {
		return n
	}
	return 18090
}

// crushPortHint 同理，从 -crush-url 的实际值取端口。
func (a *app) crushPortHint() int {
	if v := strings.TrimSpace(os.Getenv("CCRUSH_CRUSH_PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	if a.crush != nil {
		if u, err := url.Parse(a.crush.BaseURL()); err == nil {
			if n := portOfAddr(u.Host); n > 0 {
				return n
			}
		}
	}
	return 18089
}

// portOfAddr 从 "host:port" 里取端口；取不到返回 0。
func portOfAddr(addr string) int {
	_, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return 0
	}
	if n, err := strconv.Atoi(portStr); err == nil && n > 0 {
		return n
	}
	return 0
}
