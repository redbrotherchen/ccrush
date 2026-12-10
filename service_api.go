// 「设置 → 部署」里那块「服务管理」：查询状态、启动/停止/重载引擎。
//
// 【分工】pid 文件与进程身份校验仍然只在 cmd/common 里（应用中心靠它判断
// 运行状态），但 **引擎的起停归本进程**（见 engine.go）：exec.Cmd + Wait +
// syscall.Kill 比 fork 一个 shell 再解析输出短一个数量级。两边各写一套会互相
// 覆盖 pid 文件，应用中心看到的状态立刻错乱（见项目记忆里那条定论）。
//
// 【没有 restart】重启 ccrush 自己会让发起请求的连接先断，`exec.CommandContext`
// 随即把子 shell 连同它的启动步骤一起杀掉 —— 实测日志里只有「停止 ccrush」
// 没有「启动 ccrush」，服务就死在半路。所以面板只提供引擎动作；重启走应用
// 中心或 systemctl。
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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// engineAction 是本进程直接执行的引擎动作（名字 → 中文说明，仅用于日志）。
//
// 「停止之后永远点不到启动」那个老坑在这里不会再发生：stop 只打引擎，ccrush
// 的 HTTP 服务一直活着，启动按钮随时可用。
var engineAction = map[string]string{
	"start":  "启动引擎",
	"stop":   "停止引擎",
	"reload": "重载引擎",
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
// 两个 managed 字段各有含义，**不要合并**：
//   - EngineManaged：本进程能不能托管引擎（二进制找得到 + -crush-url 指本机）。
//     它决定启动 / 停止 / 重载三个按钮可用不可用。
//   - EngineOwned：引擎子进程此刻确实是本进程拉起来的。false 而 EngineManaged
//     为 true，说明引擎是别人起的（systemd / 手动），能看不能杀。
//
// 旧的单字段 Managed 保留为「至少有一个动作能做」，前端据此决定要不要显示
// 「这台机器上不归我管」那句提示。
type serviceStatus struct {
	Managed       bool       `json:"managed"`
	EngineManaged bool       `json:"engine_managed"`
	EngineOwned   bool       `json:"engine_owned"`
	Running       bool       `json:"running"`
	Procs         []procInfo `json:"procs"`
	CrushURL      string     `json:"crush_url"`
	WebPort       int        `json:"web_port"`
	CrushPort     int        `json:"crush_port"`
	CrushOK       bool       `json:"crush_ok"`
	WebOK         bool       `json:"web_ok"`
	LogDir        string     `json:"log_dir"`
	Action        string     `json:"action,omitempty"`
	Output        string     `json:"output,omitempty"`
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
	// 两项能力判定都只 stat / 读内存，不执行脚本：status 接口必须廉价。
	st.EngineManaged = a.engine.CanManage()
	st.EngineOwned = a.engine.Owned()
	st.Managed = st.EngineManaged

	// 引擎的 pid 优先取托管记录：pid 文件可能残留上一代实例的号，而 PID 会被
	// 复用，读文件得到的「存活」是假的。托管时手上的 *os.Process 才是事实。
	crushPID := a.engine.Pid()
	if crushPID == 0 {
		crushPID = readPID(pv, "crush")
	}
	for _, name := range []string{"crush", "ccrush"} {
		pid := crushPID
		if name == "ccrush" {
			pid = readPID(pv, name)
		}
		st.Procs = append(st.Procs, procInfo{Name: name, PID: pid, Running: pidAlive(pid)})
	}
	// 端口探测比 pid 更接近用户感知：进程活着但没监听 = 用不了。
	//
	// 两次探测并行发出：串行时最坏要 3 秒（两个 1.5s 都超时），而状态是轮询的，
	// 串起来会把整页拖成「点了没反应」的观感。
	// 探测地址必须跟着实际监听地址走。
	//
	// 早先这里写死 127.0.0.1，而真机/本机部署常把 -bind 绑在具体网卡上
	// （如 172.16.130.54:8090）：loopback 上没有监听，探测必然失败，状态页
	// 于是长期显示「未运行」，而服务其实好好的——状态页最不该说谎的就是这一行。
	// 绑 0.0.0.0 / :: 时翻成对应协议的回环地址（0.0.0.0 本身不可连）。
	crushURL := "http://" + probeHost(a.crushProbeHost(), "") + ":" + strconv.Itoa(st.CrushPort) + "/v1/health"
	webURL := "http://" + probeHost("", webBindHost()) + ":" + strconv.Itoa(st.WebPort) + "/api/health"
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

// handleServiceAction 执行 start|stop|reload。
//
// 路径形如 POST /api/service/start；动作名走白名单，其余 404。
//
// 三个动作全部在本进程内完成（handleEngineAction），不再 fork cmd/main：
// 引擎的 pid 与健康都在手上，fork 一层 shell 只会让错误变得含糊。
func (a *app) handleServiceAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/service/")
	if _, ok := engineAction[action]; ok {
		a.handleEngineAction(w, r, action)
		return
	}
	// restart 曾经在这里，但它是**结构上做不到**：重启的第一步是停掉 ccrush
	// 自己，发起请求的连接随即断开，`exec.CommandContext` 会把这个子 shell
	// 连同它后面的启动步骤一起杀掉（实测日志里只有「停止 ccrush」，没有
	// 之后任何「启动 ccrush」）。所以不是修 bug，是这个动作不该存在。
	if action == "restart" {
		writeErr(w, "面板不提供重启：重启 Web 控制台会让发起请求的连接先断，启动步骤跑不到。"+
			"请在应用中心重启动应用，或执行 systemctl --user restart ccrush.service。",
			http.StatusConflict)
		return
	}
	writeErr(w, "不支持的操作："+action, http.StatusNotFound)
}

// handleEngineAction 执行引擎动作：在本进程内起停子进程。
//
// 与旧版走 cmd/main 的差别在于**错误质量**：以前只能把 shell 的合并输出
// 原样丢给用户，现在能说清是哪一步失败（找不到二进制 / 端口被占 / 健康超时）。
func (a *app) handleEngineAction(w http.ResponseWriter, r *http.Request, action string) {
	ctx := r.Context()
	out, err := a.runEngineAction(ctx, action)

	st := a.collectStatus(ctx)
	st.Action = action
	st.Output = out
	if err != nil {
		writeJSONStatus(w, map[string]any{
			"error":  "操作失败：" + err.Error(),
			"action": action,
			"output": out,
			"status": st,
		}, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"action": action, "output": out, "status": st})
}

// runEngineAction 是三个引擎动作的唯一实现。
func (a *app) runEngineAction(ctx context.Context, action string) (string, error) {
	if a.engine == nil {
		return "", errors.New("引擎托管未启用")
	}
	switch action {
	case "start":
		if !a.engine.CanManage() {
			return "", errors.New("找不到可托管的 crush 引擎二进制：请把 crush 放在 ccrush 同目录，或用 -crush-bin 指定")
		}
		if a.engine.Owned() {
			return "引擎已在运行", nil
		}
		if err := a.engine.startAndWait(ctx); err != nil {
			return "", err
		}
		// 引擎刚起，crush 的注册表是空的：立刻补 claim，别等用户点开工作区才发现 404。
		a.reclaimWorkspaces(ctx)
		return "引擎已启动", nil
	case "stop":
		if !a.engine.Owned() {
			// 不是我们起的进程绝不动：那只可能是系统服务或用户手工起的，
			// 杀掉它等于越过托管边界去动别人的进程。
			return "引擎不是由本服务启动的，未执行停止", nil
		}
		if err := a.engine.Stop(); err != nil {
			return "", err
		}
		return "引擎已停止（面板仍在运行）", nil
	case "reload":
		if !a.engine.CanManage() {
			return "", errors.New("找不到可托管的 crush 引擎二进制：请把 crush 放在 ccrush 同目录，或用 -crush-bin 指定")
		}
		if err := a.engine.Stop(); err != nil {
			return "", err
		}
		if err := a.engine.startAndWait(ctx); err != nil {
			return "", err
		}
		a.reclaimWorkspaces(ctx)
		return "引擎已重载（工作区已重新认领）", nil
	}
	return "", errors.New("不支持的操作：" + action)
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

// probeHost 把「实际监听地址」翻成「可连的探测地址」。
//
// 通配地址（0.0.0.0 / ::）不能直接连，换成同协议的回环；具体地址原样使用。
// 空字符串表示调用方没有更具体的信息，回落到 127.0.0.1。
func probeHost(preferred, fallback string) string {
	host := strings.TrimSpace(preferred)
	if host == "" {
		host = strings.TrimSpace(fallback)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return "127.0.0.1"
	}
	return strings.Trim(host, "[]")
}

// webBindHost 取 -bind 里的主机部分。
func webBindHost() string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(*flagBind))
	if err != nil {
		return ""
	}
	return host
}

// crushProbeHost 取 -crush-url 里的主机部分。
func (a *app) crushProbeHost() string {
	if a.crush == nil {
		return ""
	}
	u, err := url.Parse(a.crush.BaseURL())
	if err != nil {
		return ""
	}
	return u.Hostname()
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
