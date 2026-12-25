// engine.go —— crush 引擎进程的托管（起、停、看护、重启后退避）。
//
// 【为什么引擎归本进程管，而不是继续留在包的 cmd/main 里】
// 早先 cmd/main 用服务表 + 拓扑排序拉起两个平级进程（crush、ccrush），
// 自己写 pid 文件、setsid 脱管、扫 /proc 反查端口占用者、轮询健康。那套代码
// 大半是在绕「shell 没有进程模型」的弯：拿到 $! 之后还得校验这个号是不是
// 自己的进程（PID 会被复用），进程死了 shell 也收不到通知，只能靠下一轮
// status 去发现。Go 侧有 exec.Cmd、Wait、syscall.Kill，这些都能短一个数量级。
//
// 更重要的是**知道得多**：本进程是唯一知道 crush 监听在哪、授权了哪些目录、
// 崩溃后该 reclaim 谁的人。放在 shell 里，这些信息只能靠 sed 解析 JSON 去猜，
// 早先「升级后授权目录消失」就是这么来的。
//
// 【留在 cmd/main 的那部分】
// 自举不能自举：拉起 ccrush 自己、以及 restart（把自己换掉）必须由外部做。
// 所以 cmd/main 仍然保留，但只剩「起停 ccrush」这一层。
//
// 【绝不从 PATH 找 crush】
// 开发机上 PATH 里也有一个 crush（systemd 在 18730 跑着）。按 PATH 回落到它
// 就会跟系统服务抢同一个端口，或者把用户的 crush 配置搅乱。只认「与本进程同
// 目录的 crush」和显式 -crush-bin，找不到就明确说「引擎不归我管」。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// engineStartTimeout 是拉起引擎后等它健康的上限。crush 冷启动实测 ~1s，
	// 给到 30 秒是为了容下慢盘/首次建库。
	engineStartTimeout = 30 * time.Second
	// engineStopGrace 是 TERM 之后等进程自己退出的时间，超时补 KILL。
	engineStopGrace = 5 * time.Second
	// engineStableWindow 之内再崩，说明是「反复起不来」，退避计数不重置。
	engineStableWindow = 10 * time.Minute
	// engineHealthTick 是健康轮询间隔。
	engineHealthTick = 200 * time.Millisecond
	// engineWatchdogEvery 是兜底看护间隔。
	engineWatchdogEvery = 15 * time.Second
)

// engineBackoff 是崩溃重启的退避阶梯，最后一档封顶。
//
// 为什么需要退避：引擎起不来时（端口被占、配置写坏、二进制不匹配）
// 立即重试只会把日志刷满、把 CPU 打满，而错误信息完全相同。
var engineBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

// engineBackoffFor 取第 attempt 次（从 1 开始）重试前的等待时间。
func engineBackoffFor(attempt int) time.Duration {
	if attempt <= 1 {
		return engineBackoff[0]
	}
	if attempt > len(engineBackoff) {
		return engineBackoff[len(engineBackoff)-1]
	}
	return engineBackoff[attempt-1]
}

// checkExec 确认 path 是个可执行文件。
func checkExec(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("是目录")
	}
	if st.Mode()&0o111 == 0 {
		return errors.New("没有执行权限")
	}
	return nil
}

// resolveEngineBin 定位 crush 引擎二进制。
//
// 两级：显式 -crush-bin → 本进程所在目录的 crash 兄弟文件。**没有第三级**
// （PATH 回落），理由见文件头。
func resolveEngineBin(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		if err := checkExec(p); err != nil {
			return "", fmt.Errorf("-crush-bin 不可用：%w", err)
		}
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("取不到自身可执行路径：%w", err)
	}
	p := filepath.Join(filepath.Dir(exe), "crush")
	if err := checkExec(p); err != nil {
		return "", fmt.Errorf("同目录没有可执行的 crush：%w", err)
	}
	return p, nil
}

// engineManager 托管一个 crush 引擎子进程。
//
// 状态三态，界面上要区分清楚：
//   - owned：由本进程拉起，崩了会重启；
//   - 外部：能连上但不是我起的（开发机上 systemd 那种），只读状态、不启停；
//   - 都没：引擎不在，start 会尝试拉起（前提是二进制找得到）。
type engineManager struct {
	app *app

	mu     sync.Mutex
	bin    string
	binErr error
	proc   *os.Process // 由本进程 spawn 的子进程；Wait 只对它有通知
	pid    int
	owned  bool
	// adopted 是「上一代 ccrush 留下的引擎」的 pid，>0 表示接管中。
	//
	// 它必须与 proc 分开：os.Process.Wait 只能对自己 spawn 的子进程用，对
	// 别人的进程调用会立刻返回 "no child processes"，那会被误判成崩溃、
	// 进而触发无谓的重启。接管来的进程靠 monitorAdopted 轮询看护。
	adopted  int
	stopping bool
	// restarting 保证同一时刻只有一条重启链在跑。
	restarting bool
	attempt    int
	lastStart  time.Time
}

func newEngineManager(a *app, explicitBin string) *engineManager {
	bin, err := resolveEngineBin(explicitBin)
	if err != nil {
		log.Printf("crush 引擎不由本进程托管：%v", err)
	}
	return &engineManager{app: a, bin: bin, binErr: err}
}

// localEngineAddr 把 -crush-url 拆成「本机可绑定的 host:port」。
//
// 只有本机地址才谈得上托管：远端 crush 的进程显然不在这里。
func (a *app) localEngineAddr() (string, int, bool) {
	if a.crush == nil {
		return "", 0, false
	}
	host, port, ok := splitHostPort(a.crush.BaseURL())
	if !ok {
		return "", 0, false
	}
	switch host {
	case "127.0.0.1", "localhost", "::1", "":
		return "127.0.0.1", port, true
	}
	return "", 0, false
}

// splitHostPort 从 http://host:port 里取 host/port，容忍缺省端口。
func splitHostPort(raw string) (string, int, bool) {
	u := strings.TrimSpace(raw)
	u = strings.TrimPrefix(u, "http://")
	u = strings.TrimPrefix(u, "https://")
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	if u == "" {
		return "", 0, false
	}
	host := u
	port := 80
	if i := strings.LastIndex(u, ":"); i >= 0 && i > strings.LastIndex(u, "]") {
		host = u[:i]
		p := 0
		for _, c := range u[i+1:] {
			if c < '0' || c > '9' {
				return "", 0, false
			}
			p = p*10 + int(c-'0')
		}
		if p <= 0 || p > 65535 {
			return "", 0, false
		}
		port = p
	}
	host = strings.Trim(host, "[]")
	return host, port, true
}

// Owned 报告引擎当前是否归本服务管（自己拉起的，或接管来的孤儿）。
func (m *engineManager) Owned() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.proc != nil || m.adopted > 0
}

// Pid 返回托管引擎的 pid（不归我们管就返回 0）。
func (m *engineManager) Pid() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.proc == nil && m.adopted <= 0 {
		return 0
	}
	if m.pid > 0 {
		return m.pid
	}
	return m.adopted
}

// CanManage 报告「理论上能不能由本进程拉起引擎」。
//
// 判据只有两条：二进制找得到，且 -crush-url 指向本机。真正起不起得来是
// 另一回事（端口被占之类），那由 Start 返回错误。
func (m *engineManager) CanManage() bool {
	if m == nil || m.bin == "" {
		return false
	}
	_, _, ok := m.app.localEngineAddr()
	return ok
}

// start 拉起子进程，不等待健康。
//
// Setpgid 让引擎自成进程组：ccrush 被 SIGTERM 时不会连带把引擎当成同组
// 成员一起打（那样就永远是「一起死」，看不出是谁先崩的）。停止走显式 kill。
func (m *engineManager) start() error {
	m.mu.Lock()
	if m.proc != nil {
		m.mu.Unlock()
		return nil
	}
	bin, binErr := m.bin, m.binErr
	m.mu.Unlock()
	if bin == "" {
		if binErr == nil {
			binErr = errors.New("未配置 crush 引擎二进制")
		}
		return binErr
	}
	host, port, ok := m.app.localEngineAddr()
	if !ok {
		return errors.New("-crush-url 不是本机地址，引擎不由本进程托管")
	}

	// 上一轮被 SIGKILL 的孤儿还占着端口：先按二进制路径认人清掉，
	// 否则新实例只会报 bind: address already in use，然后一直退避。
	killStaleEngines(bin)

	args := []string{"server", "--host", fmt.Sprintf("tcp://%s:%d", host, port)}
	if dir := strings.TrimSpace(*flagCrushDataDir); dir != "" {
		args = append(args, "--data-dir", dir)
	}

	logPath := filepath.Join(m.app.pkgVarDir(), "logs", "crush.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	var out *os.File
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		out = f
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = filepath.Dir(bin)
	// 打一个标记，用来在崩溃重启/异常退出后认出「这是本服务拉起的引擎」。
	// killStaleEngines 只清带标记的进程：同路径的 crush 很可能是 systemd 或
	// 用户手工起的，那不属于本应用，绝不能碰。
	cmd.Env = append(os.Environ(), engineOwnerEnv+"=1")
	if out != nil {
		cmd.Stdout = out
		cmd.Stderr = out
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		if out != nil {
			_ = out.Close()
		}
		return fmt.Errorf("拉起 crush 引擎失败：%w", err)
	}
	// 子进程已经拿到自己的 fd，父进程这份可以关掉，否则每次重启漏一个句柄。
	if out != nil {
		_ = out.Close()
	}

	m.mu.Lock()
	m.proc = cmd.Process
	m.pid = cmd.Process.Pid
	m.owned = true
	m.stopping = false
	m.lastStart = time.Now()
	pid := m.pid
	m.mu.Unlock()

	m.writePIDFile(pid)
	log.Printf("crush 引擎已启动：pid=%d %s %s", pid, bin, strings.Join(args, " "))

	// Wait 必须有人调：不调就收不到退出通知，子进程还会留成僵尸。
	go m.waitLoop(cmd.Process)
	return nil
}

// startAndWait 拉起引擎并等它健康。健康超时就把子进程杀掉，交给看护重试。
func (m *engineManager) startAndWait(ctx context.Context) error {
	if err := m.start(); err != nil {
		return err
	}
	if err := m.waitHealthy(ctx); err != nil {
		m.killChild()
		return err
	}
	return nil
}

// waitHealthy 轮询 /v1/health 直到通过或超时。
func (m *engineManager) waitHealthy(ctx context.Context) error {
	deadline := time.Now().Add(engineStartTimeout)
	for {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := m.app.crush.Health(probe)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("引擎在 %s 内没有就绪：%w", engineStartTimeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(engineHealthTick):
		}
	}
}

// ReloadConfig 向本机托管的 crush server 发 SIGHUP，让它重读磁盘配置。
// v1.2.0 起 config/set 只放行 5 个 TUI 偏好键，ccrush 直接改全局配置里的
// provider 表后，必须靠 SIGHUP 让已在运行的服务重载（见 internal/cmd/server.go
// 的 awaitStop）。非托管引擎或没有 PID 时返回错误，由调用方提示用户重启引擎。
func (m *engineManager) ReloadConfig() error {
	pid := m.Pid()
	if pid <= 0 {
		// 引擎非本进程托管（例如外部 systemd 起的）：按 -crush-url 的端口
		// 和二进制路径从 /proc 反查 PID，只向确认是本服务二进制的进程发信号。
		_, port, ok := m.app.localEngineAddr()
		if ok && m.bin != "" {
			pid = findMarkedEngineOnPort(m.bin, port)
		}
	}
	if pid <= 0 {
		return errors.New("找不到可重载的引擎进程")
	}
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		return fmt.Errorf("向引擎发送 SIGHUP 失败：%w", err)
	}
	return nil
}

// killChild 杀掉子进程但**不标记 stopping**，让 waitLoop 照常安排重启。
func (m *engineManager) killChild() {
	m.mu.Lock()
	pid := m.pid
	alive := m.proc != nil
	m.mu.Unlock()
	if !alive || pid <= 0 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 20; i++ {
		m.mu.Lock()
		alive = m.proc != nil
		m.mu.Unlock()
		if !alive {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.mu.Lock()
	alive = m.proc != nil
	m.mu.Unlock()
	if alive {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// Stop 停掉引擎。不是我们起的就什么都不做（返回 nil）。
func (m *engineManager) Stop() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	alive := m.proc != nil || m.adopted > 0
	pid := m.pid
	if pid <= 0 {
		pid = m.adopted
	}
	m.stopping = true
	m.mu.Unlock()
	if !alive || pid <= 0 {
		m.removePIDFile()
		return nil
	}

	log.Printf("停止 crush 引擎 pid=%d", pid)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(engineStopGrace)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		log.Printf("crush 引擎未响应 TERM，强制 KILL")
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	m.mu.Lock()
	m.adopted = 0
	if m.pid == pid {
		m.pid = 0
	}
	m.mu.Unlock()
	m.removePIDFile()
	return nil
}

// waitLoop 收尸。子进程退出后区分「主动停」与「意外崩」，后者安排重启。
func (m *engineManager) waitLoop(p *os.Process) {
	state, err := p.Wait()

	m.mu.Lock()
	if m.proc == p {
		m.proc = nil
		m.pid = 0
		m.owned = false
	}
	stopping := m.stopping
	// 稳定跑过 engineStableWindow 的实例崩了，说明不是「起不来」，
	// 退避计数清零，下一次立刻重试。
	if time.Since(m.lastStart) > engineStableWindow {
		m.attempt = 0
	}
	m.mu.Unlock()

	m.removePIDFile()
	if stopping {
		return
	}
	code := 0
	if state != nil {
		code = state.ExitCode()
	}
	log.Printf("crush 引擎意外退出：exit=%d err=%v，准备重启", code, err)
	m.scheduleRestart()
}

// scheduleRestart 安排一条重启链（同一时刻只允许一条）。
func (m *engineManager) scheduleRestart() {
	m.mu.Lock()
	if m.restarting {
		m.mu.Unlock()
		return
	}
	m.restarting = true
	m.mu.Unlock()

	if !m.CanManage() {
		m.mu.Lock()
		m.restarting = false
		m.mu.Unlock()
		return
	}

	go func() {
		defer func() {
			m.mu.Lock()
			m.restarting = false
			m.mu.Unlock()
		}()
		for {
			m.mu.Lock()
			if m.stopping {
				m.mu.Unlock()
				return
			}
			attempt := m.attempt
			m.mu.Unlock()

			wait := engineBackoffFor(attempt + 1)
			log.Printf("crush 引擎将在 %s 后重启（第 %d 次）", wait, attempt+1)
			time.Sleep(wait)

			m.mu.Lock()
			if m.stopping {
				m.mu.Unlock()
				return
			}
			m.attempt = attempt + 1
			m.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), engineStartTimeout+5*time.Second)
			err := m.startAndWait(ctx)
			cancel()
			if err != nil {
				log.Printf("crush 引擎重启失败：%v", err)
				continue
			}
			log.Printf("crush 引擎已恢复，重新认领授权目录")
			m.app.reclaimWorkspaces(context.Background())
			return
		}
	}()
}

// watchdog 是兜底看护：Wait 只在「子进程由我们拉起」时有效，孤儿实例
// （打包形态下被 SIGKILL 留下的那种）没人收尸。这里只做便宜的本机探测，
// 连续两次失败且手上没有子进程才安排重启，避免把正常启动过程当故障。
func (m *engineManager) watchdog(ctx context.Context) {
	// 管不了就别看护：引擎由 systemd 或别人托管时，这里每 30 秒打一条
	// 「探测失败」只是噪音，而且我们本来也无权处置。
	if !m.CanManage() {
		return
	}
	fails := 0
	tick := time.NewTicker(engineWatchdogEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := m.app.crush.Health(probe)
		cancel()
		if err == nil {
			fails = 0
			continue
		}
		m.mu.Lock()
		stopping := m.stopping
		hasChild := m.proc != nil
		m.mu.Unlock()
		if stopping || hasChild {
			// 有子进程时 Wait 会负责通知，这里不插手。
			fails = 0
			continue
		}
		fails++
		if fails < 2 {
			continue
		}
		fails = 0
		log.Printf("crush 引擎探测失败（%v），尝试重启", err)
		m.scheduleRestart()
	}
}

// ensureEngine 负责「启动时的一次性对齐」：已经在跑就认下（外部托管），
// 不在跑就自己拉起来。
func (m *engineManager) ensureEngine(ctx context.Context) {
	if m == nil {
		return
	}
	if !m.CanManage() {
		return
	}

	// 先认孤儿：引擎正回着健康检查，不代表它归我们。
	//
	// 两种可能，必须分清：
	//   - 上一代 ccrush 被 SIGKILL 留下的引擎（带本服务的标记）：它是我们的
	//     责任，必须接管——不然 pid 文件、停止按钮、崩溃重启全对不上号；
	//   - 别人起的引擎（systemd、手工）：只读监视，绝不碰。
	if err := m.app.crush.Health(ctx); err == nil {
		if pid := findMarkedEngine(m.bin); pid > 0 {
			m.mu.Lock()
			m.adopted = pid
			m.pid = pid
			m.stopping = false
			m.mu.Unlock()
			m.writePIDFile(pid)
			log.Printf("接管上一代遗留的 crush 引擎：pid=%d", pid)
			// 它已经在跑，但工作区注册表很可能是空的（旧 ccrush 的 claim 已随
			// 它一起消失）：补一次，别等用户点开工作区才 404。
			m.app.reclaimWorkspaces(ctx)
			go m.monitorAdopted(pid)
			return
		}
		log.Printf("crush 引擎已在运行（不由本进程托管，只读监视）")
		return
	}

	if err := m.startAndWait(ctx); err != nil {
		log.Printf("首次拉起 crush 引擎失败：%v", err)
		m.scheduleRestart()
		return
	}
	log.Printf("crush 引擎就绪，认领授权目录")
	m.app.reclaimWorkspaces(ctx)
}

// monitorAdopted 看护接管来的引擎：它不是本进程的子进程，收不到 Wait 通知，
// 只能轮询。判据用「还带着本服务的标记」而不是单纯 kill -0——PID 会被复用，
// 单纯判活会把一个完全无关的新进程当成我们的引擎。
func (m *engineManager) monitorAdopted(pid int) {
	cmdline := filepath.Join("/proc", strconv.Itoa(pid), "cmdline")
	environ := filepath.Join("/proc", strconv.Itoa(pid), "environ")
	for {
		time.Sleep(time.Second)

		m.mu.Lock()
		current := m.adopted
		stopping := m.stopping
		m.mu.Unlock()
		if current != pid || stopping {
			return
		}

		raw, err := os.ReadFile(cmdline)
		alive := err == nil && len(raw) > 0 && hasEnvMarker(environ)
		if alive {
			continue
		}

		m.mu.Lock()
		if m.adopted == pid {
			m.adopted = 0
			m.pid = 0
		}
		stopping = m.stopping
		m.mu.Unlock()
		m.removePIDFile()
		if stopping {
			return
		}
		log.Printf("接管的 crush 引擎 pid=%d 已退出，准备重启", pid)
		m.scheduleRestart()
		return
	}
}

// findMarkedEngine 找出「带本服务标记」的引擎 pid，没有返回 0。
//
// 只认标记，不认端口也不认路径：端口的主人随时会变，路径相同的进程更可能
// 是 systemd 或用户手工起的。标记由父进程 spawn 时注入，子进程无从伪造。
func findMarkedEngine(bin string) int {
	if bin == "" {
		return 0
	}
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid := atoiOrZero(e.Name())
		if pid <= 0 || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		argv0 := string(raw)
		if i := strings.IndexByte(argv0, 0); i >= 0 {
			argv0 = argv0[:i]
		}
		if argv0 != bin {
			continue
		}
		if !hasEnvMarker(filepath.Join("/proc", e.Name(), "environ")) {
			continue
		}
		return pid
	}
	return 0
}

// findMarkedEngineOnPort 按 argv[0] 与 --host 端口反查引擎 PID（不要求
// CCRUSH_MANAGED_ENGINE 标记，外部 systemd 起的引擎也能被 SIGHUP 重载）。
func findMarkedEngineOnPort(bin string, port int) int {
	if bin == "" || port <= 0 {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	want := fmt.Sprintf("tcp://127.0.0.1:%d", port)
	want2 := fmt.Sprintf("tcp://localhost:%d", port)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid := atoiOrZero(e.Name())
		if pid <= 0 || pid == os.Getpid() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(string(raw), "\x00")
		if len(args) == 0 || args[0] != bin {
			continue
		}
		for _, arg := range args[1:] {
			if arg == want || arg == want2 {
				return pid
			}
		}
	}
	return 0
}

func (m *engineManager) pidPath() string {
	return filepath.Join(m.app.pkgVarDir(), "pid", "crush.pid")
}

func (m *engineManager) writePIDFile(pid int) {
	p := m.pidPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(fmt.Sprintf("%d\n", pid)), 0o644)
}

func (m *engineManager) removePIDFile() {
	_ = os.Remove(m.pidPath())
}

// engineOwnerEnv 是「这个引擎由本服务拉起」的标记。
//
// 用它而不是只用路径判断：同目录的 crush 很可能正被 systemd 或用户手工跑着，
// 那是别人的进程。标记是父进程 spawn 时塞进子进程环境里的，子进程无从伪造，
// 也不会因为 ccrush 重启而失效（老引擎的标记还在）。
const engineOwnerEnv = "CCRUSH_MANAGED_ENGINE"

// killStaleEngines 清掉「本服务拉起、但已经无人收尸」的残留实例。
//
// 为什么需要它：cdrush 被 SIGKILL 时来不及 kill 子进程，那个引擎会留成孤儿
// 继续占端口，随后新的 start 只会得到 bind: address already in use 然后无限
// 退避。判据两条必须同时满足——argv[0] 就是我们的 bin，且环境里有标记：
// 只看路径会误杀别人的进程，只看端口更糟（端口属于谁完全可能变化）。
func killStaleEngines(bin string) {
	if bin == "" {
		return
	}
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid := atoiOrZero(e.Name())
		if pid <= 0 || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		argv0 := string(raw)
		if i := strings.IndexByte(argv0, 0); i >= 0 {
			argv0 = argv0[:i]
		}
		if argv0 != bin {
			continue
		}
		if !hasEnvMarker(filepath.Join("/proc", e.Name(), "environ")) {
			continue
		}
		log.Printf("清理残留的 crush 引擎实例 pid=%d", pid)
		_ = syscall.Kill(pid, syscall.SIGTERM)
		for i := 0; i < 30; i++ {
			if syscall.Kill(pid, 0) != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// hasEnvMarker 检查 /proc/<pid>/environ 里有没有「本服务拉起」的标记。
func hasEnvMarker(environPath string) bool {
	raw, err := os.ReadFile(environPath)
	if err != nil {
		return false
	}
	want := engineOwnerEnv + "="
	for _, kv := range strings.Split(string(raw), "\x00") {
		if strings.HasPrefix(kv, want) {
			return true
		}
	}
	return false
}

// atoiOrZero 把 /proc 里的数字目录名转成 pid，非数字返回 0。
func atoiOrZero(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}
