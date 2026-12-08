// ccrush: 把 ccweb（claudecode-webui）的 React 前端接到 charmbracelet/crush
// 的 REST+SSE API 上的适配后端。
//
// 形态：单 Go 二进制，托管前端静态包（web/），暴露 ccweb 期望的 /api/* 与
// /ws 契约，内部翻译成 crush server 的 /v1/* 调用与事件流。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ccrush/internal/crushapi"
)

var (
	flagBind    = flag.String("bind", "127.0.0.1:8090", "listen address")
	flagCrush   = flag.String("crush-url", "http://127.0.0.1:18730", "crush server base URL")
	flagWebDir  = flag.String("web", "", "frontend dist directory (default: ./web)")
	flagDataDir = flag.String("data", "", "data dir (default: ~/.config/ccrush)")
	flagNoAuth  = flag.Bool("no-auth", false, "disable password auth")
	flagWorkspace = flag.String("workspace", "",
		"preferred workspace path on the crush server (default: remember last used, then first non-/tmp one)")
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
}

type stateFile struct {
	Password       string `json:"password,omitempty"`
	SelectedProv   string `json:"selected_provider,omitempty"`
	SelectedModel  string `json:"selected_model,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	// WorkspacePath 记住上次绑定的工作区路径。crush server 重启会重新生成
	// workspace id，只有 path 是稳定的，靠它在列表里找回最新的 id。
	WorkspacePath string `json:"workspace_path,omitempty"`
	// 下面两项是 ccrush 自己维护的「视图层」信息：crush server 没有对应的
	// 重命名/移除概念，所以显示名与隐藏列表只存在本地 state.json 里。
	WorkspaceNames   map[string]string `json:"workspace_names,omitempty"`
	HiddenWorkspaces []string          `json:"hidden_workspaces,omitempty"`
	// 会话的置顶/归档同样是视图层偏好：crush 没有这两个字段，只在本地记住。
	PinnedSessions   map[string]bool `json:"pinned_sessions,omitempty"`
	ArchivedSessions map[string]bool `json:"archived_sessions,omitempty"`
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

	mux := http.NewServeMux()
	a.routes(mux)

	srv := &http.Server{
		Addr:              *flagBind,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("ccrush listening on http://%s (crush: %s, web: %s, auth: %v)", *flagBind, *flagCrush, a.webDir, !*flagNoAuth)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func (a *app) statePath() string { return filepath.Join(a.data, "state.json") }

func (a *app) loadState() {
	if b, err := os.ReadFile(a.statePath()); err == nil {
		_ = json.Unmarshal(b, &a.state)
	}
	if a.state.PermissionMode == "" {
		a.state.PermissionMode = "default"
	}
}

func (a *app) saveState() {
	a.mu.Lock()
	b, _ := json.MarshalIndent(a.state, "", "  ")
	path := a.statePath()
	a.mu.Unlock()
	_ = os.WriteFile(path, b, 0o600)
}

// ---- 认证：密码换令牌（ccweb TokenGate 契约） ----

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
	defer au.app.mu.Unlock()
	exp, ok := au.tokens[tok]
	return ok && time.Now().Before(exp)
}

func (au *auth) grant() string {
	tok := randHex(16)
	au.app.mu.Lock()
	au.tokens[tok] = time.Now().Add(7 * 24 * time.Hour)
	au.app.mu.Unlock()
	return tok
}

func (au *auth) revoke(tok string) {
	au.app.mu.Lock()
	delete(au.tokens, tok)
	au.app.mu.Unlock()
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
	mux.HandleFunc("/api/skills/doc", g(a.handleSkillDoc))
	mux.HandleFunc("/api/skills/import", g(a.handleSkillImport))
	mux.HandleFunc("/ws", g(a.handleWS))

	// 未实现但前端可容忍的接口：503 + 中文提示（前端会静默/局部降级）
	for _, p := range []string{
		"/api/claude/status", "/api/sandbox", "/api/settings/models",
		"/api/attachments", "/api/history/rows", "/api/history/subagent-usage",
		"/api/history/export", "/api/history/preview", "/api/history/goal-tail",
		"/api/fs/search", "/api/fs/complete", "/api/fs/raw", "/api/fs/blob",
		"/api/fs/download", "/api/fs/list", "/api/fs/host-file", "/api/fs/mkdir",
		"/api/fs/access", "/api/dirs", "/api/dirs/remove", "/api/projects",
	} {
		p := p
		mux.HandleFunc(p, g(func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, "此功能在当前后端未实现", http.StatusServiceUnavailable)
		}))
	}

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
		if strings.HasPrefix(clean, "assets/") {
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
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, index)
}
