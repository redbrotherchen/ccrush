package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fallbackMarker 是兜底那句错误里的固定片段，测试靠它判断「这条是被兜底拦下的，
// 还是命中了自己的 handler（handler 自己也可能回 404/5xx，那不算被抢）」。
const fallbackMarker = "当前后端不存在"

// newFallbackTestApp 造一个带前端包的 app。
//
// `webDir` 里必须真的放着 index.html：漏掉 `/api/` 兜底的后果是「请求掉到
// handleStatic、拿到 index.html + 200」，webDir 为空时未注册路径反而会得到
// 404（`frontend not built`），测试就抓不到真正的回归了。
func newFallbackTestApp(t *testing.T, authDisabled bool) *app {
	t.Helper()
	dir := t.TempDir()
	web := filepath.Join(dir, "web")
	if err := os.MkdirAll(filepath.Join(web, "assets"), 0o755); err != nil {
		t.Fatalf("建前端目录失败：%v", err)
	}
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<!doctype html><title>SPA</title>"), 0o644); err != nil {
		t.Fatalf("写 index.html 失败：%v", err)
	}
	a := newTestApp("http://127.0.0.1:1", filepath.Join(dir, "data"))
	a.webDir = web
	// routes() 里的 g() 走 a.auth.check；newTestApp 不造鉴权，这里补上。
	a.auth = newAuth(a, authDisabled)
	return a
}

// registeredAPIPatterns 从 main.go 源码里抽出注册过的 `/api/...` 模式。
//
// 为什么从源码抽而不手写一份：`schedule_route_test.go` 就是用源码文本钉住路由的
// （那里防的是「漏注册 → 掉到 handleStatic → 前端把 HTML 当空列表」）。手写清单迟早
// 与 `routes()` 漂移，而「已注册路由不被兜底抢走」这条恰恰要求覆盖**全部**注册项。
//
// 带尾斜杠的是子树模式（`/api/im/hook/`、`/api/service/`、`/api/runtime/lsps/`），
// 下面补齐一个子路径一起测；精确模式直接用原样。
func registeredAPIPatterns(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("读 main.go 失败：%v", err)
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`HandleFunc\("(/api/[^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		p := m[1]
		if p == "/api/" || seen[p] { // `/api/` 就是兜底本身，跳过
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) < 30 {
		t.Fatalf("只抽到 %d 条 /api 路由，抽取方式可能已失效", len(out))
	}
	return out
}

// TestUnregisteredAPIIsNotFoundNotSPA 钉住「未注册的 /api/* 必须返回 404 + JSON」。
//
// 为什么这条要紧：handleStatic 对未知路径回落 index.html + **200**（SPA 深链需要
// 它），而前端 `apiFetch` 只在 `!res.ok` 时抛错——于是「后端没这个接口」被伪装成
// 「接口成功、返回一整页 HTML」，调用方把字符串当对象用，表现成面板空白或数据错乱，
// 排查时完全看不出是路由缺失。`/api/git/*` 与 `/api/terminal/slots` 正是这种状态：
// 前端留着完整实现，后端从来没有任何一处注册过它们。
func TestUnregisteredAPIIsNotFoundNotSPA(t *testing.T) {
	a := newFallbackTestApp(t, true)
	mux := http.NewServeMux()
	a.routes(mux)

	for _, path := range []string{
		"/api/git/status",        // 前端 GitPanel 在用，后端从未实现
		"/api/terminal/slots",    // 前端 TerminalView 在用，后端从未实现
		"/api/mcp/auth/callback", // 前端有调用点
		"/api/typo-in-the-name",  // 拼错路径
		"/api/",                  // 兜底自身
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s 状态码 %d，期望 404（掉到 handleStatic 会变成 200 + HTML）", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
			t.Errorf("%s Content-Type %q，期望 JSON", path, got)
		}
		// 关键断言：绝不能是 HTML。哪天兜底被删，这里就会拿到 index.html。
		body := rec.Body.String()
		if strings.HasPrefix(strings.TrimSpace(body), "<") {
			t.Fatalf("%s 返回了 HTML（请求漏进了 SPA 兜底）：%.40s", path, body)
		}
		var parsed map[string]string
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			t.Fatalf("%s 响应不是 JSON 对象：%q", path, body)
		}
		// 前端 httpAdvice 优先读 body.error；空的话用户只会看到一个裸状态码。
		if parsed["error"] == "" {
			t.Errorf("%s 的 error 字段为空，界面上会退化成「HTTP 404」这种没有信息量的提示", path)
		}
		// 错误里带上路径：排查时能直接看出是哪个接口没注册。
		if !strings.Contains(parsed["error"], path) {
			t.Errorf("%s 的 error 应当包含路径名，实际：%q", path, parsed["error"])
		}
	}
}

// TestEveryRegisteredRouteBeatsFallback 逐条验证已注册路由都优先于 `/api/` 兜底。
//
// ServeMux 按「最长前缀优先」匹配，所以精确路径与更深的子树都该命中自己的 handler。
// 这条不是纯理论担心：`/api/im/hook/`（平台回调，靠签名而非 Bearer 放行）一旦被兜底
// 盖掉，表现是 IM 入站全部 404，而 404 看起来又像「路由没配对」，会往最不像的方向查。
//
// 用的是 `mux.Handler(req)`：它**只做路由匹配、不执行 handler**。逐条发真实请求会
// 让 `/api/service/*` 去跑 systemctl、让一堆 handler 去打假 crush 超时，测的既慢又是
// 无关的东西；这里要回答的只有「兜底有没有把某条已注册路径抢走」这一件事。
func TestEveryRegisteredRouteBeatsFallback(t *testing.T) {
	a := newFallbackTestApp(t, true)
	mux := http.NewServeMux()
	a.routes(mux)

	// 兜底自己的 handler 长这样（未注册路径才会拿到它）。
	fallbackProbe := httptest.NewRecorder()
	mux.ServeHTTP(fallbackProbe, httptest.NewRequest(http.MethodGet, "/api/definitely-not-registered", nil))
	if !strings.Contains(fallbackProbe.Body.String(), fallbackMarker) {
		t.Fatalf("连兜底本身都没命中，测试环境不对：%s", fallbackProbe.Body.String())
	}

	for _, pattern := range registeredAPIPatterns(t) {
		// 子树模式补一个子路径一起测（原样带斜杠的那条也一并测）。
		paths := []string{pattern}
		if strings.HasSuffix(pattern, "/") {
			paths = append(paths, pattern+"sample")
		}
		for _, path := range paths {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			_, handlerPattern := mux.Handler(req)
			if handlerPattern == "/api/" {
				t.Errorf("%s 被 /api/ 兜底抢走了（命中的模式 = %q，期望它自己的注册）", path, handlerPattern)
			}
		}
	}
}

// TestSPAPathsStillFallBackToIndex 验证非 /api 的前端深链照旧回落 index.html。
//
// 兜底只圈住 `/api/` 子树。OAuth 回调 `/oauth/mcp/callback`（lib/mcpAuth）与飞牛
// 目录授权回调 `/callback`（lib/fnosAuth）都是**浏览器导航**进来的，靠 SPA 兜底渲染
// 回调页——把它们变成 404 会直接打断授权流程。
func TestSPAPathsStillFallBackToIndex(t *testing.T) {
	a := newFallbackTestApp(t, true)
	mux := http.NewServeMux()
	a.routes(mux)

	for _, path := range []string{
		"/",
		"/callback",           // lib/fnosAuth 的 AUTH_CALLBACK_PATH
		"/oauth/mcp/callback", // lib/mcpAuth 的 MCP_CALLBACK_PATH
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s 状态码 %d，期望 200（SPA 深链必须照旧回落）", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "<!doctype html>") {
			t.Errorf("%s 没有返回 index.html：%.60s", path, rec.Body.String())
		}
	}
}

// TestUnregisteredAPIRequiresAuth 验证兜底套了 g()：未登录时先 401。
//
// 与本项目其余路由同一条口径（鉴权是逐条手写包装的，漏一条就是公开接口，见
// schedule_route_test）。顺带的好处是不给未鉴权请求区分「这条路径不存在」和
// 「存在但你没登录」。
func TestUnregisteredAPIRequiresAuth(t *testing.T) {
	a := newFallbackTestApp(t, false)
	mux := http.NewServeMux()
	a.routes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/git/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("未登录时状态码 %d，期望 401（兜底漏了 g()）", rec.Code)
	}
}
