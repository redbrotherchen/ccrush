// ccrush: 把 ccweb（claudecode-webui）的 React 前端接到 charmbracelet/crush
// 的 REST+SSE API 上的适配后端。
//
// 形态：单 Go 二进制，托管前端静态包（web/），暴露 ccweb 期望的 /api/* 与
// /ws 契约，内部翻译成 crush server 的 /v1/* 调用与事件流。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"ccrush/internal/crushapi"
	"ccrush/internal/schedule"
)

var (
	flagBind      = flag.String("bind", "127.0.0.1:8090", "listen address")
	flagCrush     = flag.String("crush-url", "http://127.0.0.1:18730", "crush server base URL")
	flagWebDir    = flag.String("web", "", "frontend dist directory (default: ./web)")
	flagDataDir   = flag.String("data", "", "data dir (default: ~/.config/ccrush)")
	flagNoAuth    = flag.Bool("no-auth", false, "disable password auth")
	flagWorkspace = flag.String("workspace", "",
		"preferred workspace path on the crush server (default: remember last used, then first non-/tmp one)")
	// flagCrushBin / flagCrushDataDir 是引擎托管用的：不填就按「同目录的 crush」
	// 和「不传 --data-dir」处理（交给 crush 自己按 XDG 规则挑）。
	flagCrushBin     = flag.String("crush-bin", "", "crush engine binary (default: ./crush next to this executable)")
	flagCrushDataDir = flag.String("crush-data-dir", "", "crush engine --data-dir (default: crush's own XDG rules)")
)

// app 承载全局状态。
type app struct {
	crush  *crushapi.Client
	webDir string
	data   string
	auth   *auth
	hub    *hub

	preferPath string // -workspace 指定的工作区路径（最高优先级）

	mu     sync.Mutex // 保护 ws 缓存 / state / tokens
	wsID   string
	wsPath string
	wsAt   time.Time

	state stateFile

	// modelsCache 是最近一次成功读到的模型视图（provider 表 + 选中项）。
	// 「设置 → 大模型」是读写同一份表的界面：读失败时返回空白表会让用户以为
	// 配置丢了，照着空表保存一次就真的把 provider 删掉。所以读失败用这份兜底。
	modelsCache *modelsView

	// security 是 IM 渠道凭据的独立存储（`.security.json`，0600）。
	// 与 state.json 分开的理由见 security.go 顶部注释。
	security *securityStore

	// im 是 IM 消息桥（把 IM 入站消息交给 crush 的 agent，再把回复送回去）。
	// 走的是 crush 的 session API，不是 MCP——理由见 im_bridge.go 顶部注释。
	im *imBridge

	// 自动化任务：schedStore 读写 schedules.json，sched 是调度循环，
	// schedRun 提供「到期 → 投进哪个会话」的投递动作。见 schedule_run.go。
	schedStore *schedule.Store
	sched      *schedule.Runner
	schedRun   *scheduleRunner

	// engine 托管 crush 引擎子进程（起/停/看护）。为 nil 表示本进程不管引擎。
	// 为什么引擎归这里管，见 engine.go 顶部注释。
	engine *engineManager
}

type stateFile struct {
	Password       string `json:"password,omitempty"`
	SelectedProv   string `json:"selected_provider,omitempty"`
	SelectedModel  string `json:"selected_model,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	// WorkspacePath 记住上次绑定的工作区路径。crush server 重启会重新生成
	// workspace id，只有 path 是稳定的，靠它在列表里找回最新的 id。
	WorkspacePath string `json:"workspace_path,omitempty"`
	// AuthorizedDirs 是用户授权过的全部目录，**这份清单才是权威**。
	//
	// 为什么必须落盘：crush server 的工作区注册表在它自己的进程里，重启即空
	// （claim 是「客户端持有」的语义，客户端不回来就没有人替它登记）。早先这份
	// 清单只活在 crush 的内存里，生命周期脚本又只重新 claim 一个默认目录，于是
	// 用户添加的目录在升级/重载后无声消失——表面看像「授权丢了」。
	// 现在由 ccrush 自己记住清单，启动与每次 crush 重载后逐条重新 claim。
	AuthorizedDirs []string `json:"authorized_dirs,omitempty"`
	// 下面两项是 ccrush 自己维护的「视图层」信息：crush server 没有对应的
	// 重命名/移除概念，所以显示名与隐藏列表只存在本地 state.json 里。
	WorkspaceNames   map[string]string `json:"workspace_names,omitempty"`
	HiddenWorkspaces []string          `json:"hidden_workspaces,omitempty"`
	// IMEnabled 记住用户是否把 IM 桥打开了。
	//
	// 这是界面偏好（想不想开），不是凭据——凭据在 .security.json。
	// 落盘的作用是让重启后自动恢复，不然每天都得手动点一次「启动」。
	IMEnabled bool `json:"im_enabled,omitempty"`
	// 会话的置顶/归档同样是视图层偏好：crush 没有这两个字段，只在本地记住。
	PinnedSessions   map[string]bool `json:"pinned_sessions,omitempty"`
	ArchivedSessions map[string]bool `json:"archived_sessions,omitempty"`
	// AccessTokens 是**已经发出去的登录令牌**（令牌 → 过期时刻，RFC3339）。
	//
	// 早先只放在内存里，重启一次服务就把所有人踢回登录页：用户每次升级/重启
	// 都得先退出再重新登录，否则界面停在鉴权页、看起来像「Cookie 过期」。
	// 落到 state.json（0600）之后，登录一次能一直用到过期。
	AccessTokens map[string]string `json:"access_tokens,omitempty"`
	// 通用页那三项界面偏好。crush 自己的配置里没有对应字段，早先 settingsPayload
	// 直接返回常量（locale 恒 "zh"、font_size 恒 14），PUT 上来的值被静默丢掉，
	// 回读又变回默认——用户看到的就是「语言/字号保存不上」。
	Locale       string `json:"locale,omitempty"`
	FontSize     int    `json:"font_size,omitempty"`
	TitleCadence string `json:"title_cadence,omitempty"`
}

func main() {
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	dataDir := *flagDataDir
	if dataDir == "" {
		home, _ := os.UserHomeDir()
		dataDir = filepath.Join(home, ".config", "ccrush")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("mkdir data dir: %v", err)
	}

	a := &app{
		crush:      crushapi.New(*flagCrush),
		webDir:     *flagWebDir,
		data:       dataDir,
		preferPath: *flagWorkspace,
		security:   newSecurityStore(dataDir),
	}
	if a.webDir == "" {
		a.webDir = "web"
	}
	a.loadState()
	a.auth = newAuth(a, *flagNoAuth)
	a.hub = newHub(a)
	// 后台常驻订阅当前 workspace 的 crush 事件流：只在「有客户端打开会话」
	// 时订阅的话，permission_request 会落在没人在听的窗口里丢掉——agent
	// 会一直等审批，前端也不弹卡（看起来像「审批卡不弹/反复弹」）。
	a.hub.loopSubscribe()
	// IM 消息桥：会话映射单独落一份 `.im-sessions.json`（不含凭据）。
	//
	// 这里只构造、不启动。**启动交给用户显式操作**（前端「启动」按钮，或
	// 重启应用后的自动恢复，见 imRestore）。理由：凭据可能还没填全，
	// 一上来就起轮询只会刷错误日志。
	a.im = newIMBridge(a, newIMSessionStore(dataDir))
	a.im.Restore()
	// 自动化任务：任务清单落在 dataDir/schedules.json（升级/卸载都不丢，
	// 因为它随 -data 指向共享配置目录，见 template/cmd/common）。
	// 只构造、不启动——调度循环要等 bg 就绪后再拉起（见下）。
	// 文件损坏时 Open 返回错误：这里只记日志、把功能停用（handlers 回 503），
	// 绝不清空用户任务，更不能让整个面板起不来。
	if store, err := schedule.Open(filepath.Join(dataDir, "schedules.json")); err != nil {
		log.Printf("自动化任务已停用（读取 schedules.json 失败）：%v", err)
	} else {
		a.schedStore = store
		a.schedRun = newScheduleRunner(a)
	}
	// 引擎托管：起/停/看护 crush 子进程。二进制或本机地址缺一个就不托管，
	// 那时行为与旧版一致（只连外部引擎），见 engine.go 顶部注释。
	a.engine = newEngineManager(a, *flagCrushBin)

	// 这里**不再**起 re-claim 轮询。整表 re-claim 只在三个时刻跑一次：
	//   1. ccrush 启动（engine.ensureEngine 拉起/接管引擎后）；
	//   2. 服务面板手动 start / reload，以及引擎崩溃被本服务拉起后的认领；
	//   3. 用户添加新工作区（handleWorkspaceAdd 当场 claim 该目录）。
	// 日常读工作区列表、WS tick、IM 入站、模型视图读取都不再跑整表 re-claim，
	// 需要时只针对单个 path 补认领（幂等），避免周期性刷新把启动动作变成后台写。
	// 安装脚本也不再 claim：crush 的工作区注册表不持久化，安装期临时起一个
	// crush、claim 完再杀掉，等于没做（详见 install_callback 第 6 节）。
	// 定时轮询会把一次性启动动作变成永久后台写，日志被空转刷满。

	mux := http.NewServeMux()
	a.routes(mux)

	srv := &http.Server{
		Addr:              *flagBind,
		Handler:           withAccessLog(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// 引擎的启动与看护放在后台：拉起要等健康，阻塞在这里会让面板在引擎
	// 慢启动期间完全打不开——而那正是用户最想点开面板看状态的时刻。
	bg, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	go a.engine.ensureEngine(bg)
	go a.engine.watchdog(bg)

	// 自动化任务的调度循环：跟着 bg 起停（bgCancel 一调，Start 里的 select 就返回）。
	// 启动即补投一次停机期间到期的任务。引擎此时可能还没好——投递会把「不可达」
	// 当临时故障上报，runner 不记账，下一轮（30s）再试，不会因此丢掉一次性任务。
	if a.schedStore != nil {
		a.sched = schedule.NewRunner(a.schedStore, a.schedRun.deliver, nil)
		go a.sched.Start(bg)
	} else {
		log.Printf("自动化任务不可用：schedules.json 读取失败")
	}

	// 收到 TERM 时先停引擎再退：不然 ccrush 被 `cmd/main stop` 收掉之后，
	// 引擎会留成孤儿（Setpgid 已让它脱离本进程组，不会被一起打）。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		bgCancel()
		if err := a.engine.Stop(); err != nil {
			log.Printf("停止 crush 引擎出错：%v", err)
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	ln, err := listenForBind(*flagBind)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("ccrush listening on http://%s (crush: %s, web: %s, auth: %v)", *flagBind, *flagCrush, a.webDir, !*flagNoAuth)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// listenForBind 按绑定地址选监听族：默认只监听 IPv4。
//
// Go 的 net.Listen("tcp", "0.0.0.0:port") 会把 0.0.0.0 当 unspecified wildcard，
// 在 Linux 上走 AF_INET6 双栈监听（:::port）——IPv6 也跟着开口，应用商店审核
// 要求默认关闭。这里显式按 host 选 tcp4/tcp6：IPv4 地址（含 0.0.0.0 与空 host）
// 只绑 IPv4；只有显式写了 IPv6 地址（[::]:port、[::1]:port）才绑 IPv6。
func listenForBind(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	network := "tcp4"
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		network = "tcp6"
	}
	return net.Listen(network, addr)
}

func (a *app) statePath() string { return filepath.Join(a.data, "state.json") }

func (a *app) loadState() {
	if b, err := os.ReadFile(a.statePath()); err == nil {
		_ = json.Unmarshal(b, &a.state)
	}
	if a.state.PermissionMode == "" {
		a.state.PermissionMode = "default"
	}
	// 旧 state.json 里没有这三项：补默认值，别让接口回空串让前端再兜一次。
	if a.state.Locale == "" {
		a.state.Locale = "zh"
	}
	if a.state.FontSize <= 0 {
		a.state.FontSize = 15
	}
	if a.state.TitleCadence == "" {
		a.state.TitleCadence = "first-prompt"
	}
}

func (a *app) saveState() {
	a.mu.Lock()
	b, _ := json.MarshalIndent(a.state, "", "  ")
	path := a.statePath()
	a.mu.Unlock()
	_ = os.WriteFile(path, b, 0o600)
}

// imEnabled 读「用户是否想让 IM 桥运行」。
func (a *app) imEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.IMEnabled
}

// setIMEnabled 记下开关并落盘。
//
// 只在状态真的变了才写盘：Start/Stop 内部会调它，重复调用不该产生写放大。
func (a *app) setIMEnabled(on bool) {
	a.mu.Lock()
	if a.state.IMEnabled == on {
		a.mu.Unlock()
		return
	}
	a.state.IMEnabled = on
	a.mu.Unlock()
	a.saveState()
}

// ---- 认证：密码换令牌（ccweb TokenGate 契约） ----

// tokenTTL 是一个登录令牌的有效期。
//
// 用户的原话是「登录一次管 48 小时或者 7 天」：这里按 7 天给，并且**跨重启保留**
// （见 `AccessTokens`）。早先令牌只在内存里、重启即失效，于是每次升级都要先退出
// 再登录，看起来就像「Cookie 过期了」。
const tokenTTL = 7 * 24 * time.Hour

type auth struct {
	app      *app
	disabled bool
	tokens   map[string]time.Time // guarded by app.mu
}

func newAuth(a *app, disabled bool) *auth {
	au := &auth{app: a, disabled: disabled, tokens: map[string]time.Time{}}
	if disabled {
		return au
	}
	if a.state.Password == "" {
		a.state.Password = randHex(8) // 16 位
		a.saveState()
		log.Printf("generated access password: %s (see %s)", a.state.Password, a.statePath())
	}
	// 把上次落盘的令牌装回内存：重启不该让所有浏览器掉回登录页。
	// 顺手丢掉已经过期的，别让 state.json 一直长。
	now := time.Now()
	dirty := false
	for tok, raw := range a.state.AccessTokens {
		exp, err := time.Parse(time.RFC3339, raw)
		if err != nil || !now.Before(exp) {
			delete(a.state.AccessTokens, tok)
			dirty = true
			continue
		}
		au.tokens[tok] = exp
	}
	if dirty {
		a.saveState()
	}
	return au
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))[:n*2]
	}
	return hex.EncodeToString(b)
}

func (au *auth) check(r *http.Request) bool {
	if au.disabled {
		return true
	}
	tok := r.URL.Query().Get("token")
	if tok == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			tok = strings.TrimPrefix(h, "Bearer ")
		}
	}
	if tok == "" {
		return false
	}
	au.app.mu.Lock()
	exp, ok := au.tokens[tok]
	au.app.mu.Unlock()
	return ok && time.Now().Before(exp)
}

func (au *auth) grant() string {
	tok := randHex(16)
	exp := time.Now().Add(tokenTTL)
	au.app.mu.Lock()
	au.tokens[tok] = exp
	if au.app.state.AccessTokens == nil {
		au.app.state.AccessTokens = map[string]string{}
	}
	au.app.state.AccessTokens[tok] = exp.UTC().Format(time.RFC3339)
	au.app.mu.Unlock()
	au.app.saveState()
	return tok
}

func (au *auth) revoke(tok string) {
	au.app.mu.Lock()
	delete(au.tokens, tok)
	delete(au.app.state.AccessTokens, tok)
	au.app.mu.Unlock()
	au.app.saveState()
}

func (a *app) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.auth.check(r) {
			writeErr(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// routes 注册全部路由。
func (a *app) routes(mux *http.ServeMux) {
	// 免鉴权
	mux.HandleFunc("/api/health", a.handleHealth)
	mux.HandleFunc("/api/info", a.handleInfo)
	mux.HandleFunc("/api/auth/login", a.handleLogin)
	mux.HandleFunc("/api/auth/logout", a.handleLogout)

	g := a.guard
	mux.HandleFunc("/api/settings", g(a.handleSettings))
	// 大模型设置：拉目录 / 验证模型（表单未保存时也能用，见 settings_llm.go）
	mux.HandleFunc("/api/settings/models", g(a.handleSettingsModels))
	mux.HandleFunc("/api/settings/verify", g(a.handleSettingsVerify))
	mux.HandleFunc("/api/workspaces", g(a.handleWorkspaces))
	mux.HandleFunc("/api/workspaces/current", g(a.handleWorkspaceCurrent))
	mux.HandleFunc("/api/workspaces/rename", g(a.handleWorkspaceRename))
	mux.HandleFunc("/api/sessions", g(a.handleSessions))
	mux.HandleFunc("/api/session", g(a.handleSession))
	mux.HandleFunc("/api/session/ensure", g(a.handleSession))
	mux.HandleFunc("/api/conversations", g(a.handleConversations))
	mux.HandleFunc("/api/history/transcript", g(a.handleTranscript))
	mux.HandleFunc("/api/fs/tree", g(a.handleFsTree))
	mux.HandleFunc("/api/fs/file", g(a.handleFsFile))
	mux.HandleFunc("/api/fs/stat", g(a.handleFsStat))
	// 技能中心：读的是 crush 自己的加载路径（见 skills.go）
	mux.HandleFunc("/api/skills", g(a.handleSkillsList))
	// 自定义命令（/v1/workspaces/{id}/commands）：与技能一起进 `/` 菜单
	mux.HandleFunc("/api/commands", g(a.handleCommands))
	mux.HandleFunc("/api/skills/doc", g(a.handleSkillDoc))
	mux.HandleFunc("/api/skills/import", g(a.handleSkillImport))
	// 授权目录：目录浏览器 / 可写性探测 / 新建 / 撤销（见 fs_dirs_api.go）
	mux.HandleFunc("/api/dirs", g(a.handleDirs))
	mux.HandleFunc("/api/dirs/remove", g(a.handleDirsRemove))
	mux.HandleFunc("/api/fs/list", g(a.handleFsList))
	mux.HandleFunc("/api/fs/mkdir", g(a.handleFsMkdir))
	mux.HandleFunc("/api/fs/access", g(a.handleFsAccess))
	// 服务管理：status|logs|start|stop|restart|reload（见 service_api.go）
	mux.HandleFunc("/api/service/", g(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/service/status":
			a.handleServiceStatus(w, r)
		case r.URL.Path == "/api/service/logs":
			a.handleServiceLogs(w, r)
		default:
			a.handleServiceAction(w, r)
		}
	}))
	// 工作区运行时：MCP / 技能 / LSP / 主题 / 权限模式，以及 config/set 单键写入
	// （见 runtime.go）。逐项读写，与 /api/settings 的整体替换语义分开。
	mux.HandleFunc("/api/runtime", g(a.handleRuntime))
	mux.HandleFunc("/api/runtime/config", g(a.handleRuntimeConfig))
	mux.HandleFunc("/api/runtime/permission", g(a.handleRuntimePermission))
	mux.HandleFunc("/api/runtime/mcp", g(a.handleRuntimeMcp))
	mux.HandleFunc("/api/runtime/skills", g(a.handleRuntimeSkill))
	mux.HandleFunc("/api/runtime/theme", g(a.handleRuntimeTheme))
	mux.HandleFunc("/api/runtime/lsps/", g(a.handleRuntimeLsps))
	// IM 渠道凭据：GET 掩码 / PUT 保存（见 security.go）
	mux.HandleFunc("/api/security", g(a.handleSecurity))
	// IM 消息桥：状态 / 启停 / 渠道回调（见 im_api.go）
	mux.HandleFunc("/api/im/status", g(a.handleIMStatus))
	mux.HandleFunc("/api/im/start", g(a.handleIMControl))
	mux.HandleFunc("/api/im/stop", g(a.handleIMControl))
	mux.HandleFunc("/api/im/reload", g(a.handleIMControl))
	// 微信扫码绑定（ilink 扫码登录）：申请二维码 + 长轮询状态。走鉴权，因为是本机用户操作。
	mux.HandleFunc("/api/im/weixin/qr/start", g(a.handleWeixinQRStart))
	mux.HandleFunc("/api/im/weixin/qr/poll", g(a.handleWeixinQRPoll))
	// 回调入口**不能**套 g()：IM 平台推过来的请求只带自己的签名（HMAC 头、
	// 或者微信/飞书的加密体），不可能带我们的 Bearer token。套上鉴权就等于
	// 把入站全部 401 掉——实测就是这样，签名算对了也进不来。
	//
	// 安全性不靠这层：每个渠道的 handler 自己校验（webhook 的 HMAC-SHA256、
	// 飞书的 verificationToken、钉钉的 sign、企业微信的 AES + 签名、QQ 的
	// Ed25519）。少一层鉴权不等于少一层校验。
	mux.HandleFunc("/api/im/hook/", a.handleIMHook)
	mux.HandleFunc("/ws", g(a.handleWS))

	// 自动化任务：列表/增删改一体（handleSchedules 内部按 method 分派），
	// 外加动作与投递记录两个子路径。三条都**必须**套 g()——本项目鉴权是逐条
	// 路由手写包装的，漏一条就是公开接口（schedule_route_test 用源码文本钉住这点）。
	// 也不能进下面的 503 占位表：否则 /api/schedules 会掉到末尾的 handleStatic，
	// 返回 index.html + 200，前端把 HTML 当空列表，表现成「一个任务都没有」而非报错。
	mux.HandleFunc("/api/schedules", g(a.handleSchedules))
	mux.HandleFunc("/api/schedules/action", g(a.handleScheduleAction))
	mux.HandleFunc("/api/schedules/deliveries", g(a.handleScheduleDeliveries))

	// 未实现但前端可容忍的接口：503 + 中文提示（前端会静默/局部降级）
	for _, p := range []string{
		"/api/sandbox",
		"/api/attachments", "/api/history/rows", "/api/history/subagent-usage",
		"/api/history/export", "/api/history/preview",
		"/api/fs/search", "/api/fs/complete", "/api/fs/raw", "/api/fs/blob",
		"/api/fs/download", "/api/fs/host-file", "/api/projects",
	} {
		p := p
		mux.HandleFunc(p, g(func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, "此功能在当前后端未实现", http.StatusServiceUnavailable)
		}))
	}

	// 未注册的 /api/* 一律 404 + JSON，**不能掉到末尾的 handleStatic**。
	//
	// 为什么单独拦这一层：handleStatic 对未知路径回落 index.html + **200**（SPA
	// 深链需要它），而 `apiFetch` 只在 `!res.ok` 时抛错——于是「后端没有这个接口」
	// 会被伪装成「接口成功、返回了一整页 HTML」。调用方拿到一个字符串当对象用，
	// 表现成面板空白或数据错乱，而不是一句「接口不存在」，最难查（`/api/schedules`
	// 漏注册当初就是这么发现的，见上面那条注释）。
	//
	// 逐个补 503 占位（下面那张表）只能管住已知的那几条，新增一个前端调用就再踩
	// 一次；这里按 `/api/` 子树兜底，任何漏注册当场暴露成明确错误。
	//
	// 上面已注册的路径（含 `/api/im/hook/` 这类子树）都比 `/api/` 更具体，
	// ServeMux 按最长前缀优先匹配，不会被这里盖掉——api_fallback_test 钉住这点。
	//
	// 与 503 那张表的分工：503 = 「我们知道这个接口、刻意先不做，前端会优雅降级」；
	// 404 = 「没人注册过这条路径」，多半是写错名字或对应功能已经下线（如 /api/git/*、
	// /api/terminal/slots：前端还留着实现，后端从来没有）。
	mux.HandleFunc("/api/", g(func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, "此接口在当前后端不存在："+r.URL.Path, http.StatusNotFound)
	}))

	mux.HandleFunc("/", a.handleStatic)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// handleStatic 服务前端静态包；未知路径回落 index.html（SPA）。
func (a *app) handleStatic(w http.ResponseWriter, r *http.Request) {
	clean := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if clean == "." || clean == "" || clean == "/" {
		clean = "index.html"
	}
	full := filepath.Join(a.webDir, clean)
	if st, err := os.Stat(full); err == nil && !st.IsDir() {
		if clean == "index.html" {
			// 入口 HTML 绝不能缓存：文件名是固定的，一缓存就会让 iframe 里
			// 的旧页面继续引用已被清理的旧哈希 chunk（表现为静态资源 404）。
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else if strings.HasPrefix(clean, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeFile(w, r, full)
		return
	}
	index := filepath.Join(a.webDir, "index.html")
	if _, err := os.Stat(index); err != nil {
		http.Error(w, "frontend not built: "+index, http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	http.ServeFile(w, r, index)
}
