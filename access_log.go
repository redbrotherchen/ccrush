package main

import (
	"log"
	"net/http"
	"strings"
	"time"
)

// accessLogWriter 只为了拿到响应码：其余全部委托给底层 ResponseWriter。
type accessLogWriter struct {
	http.ResponseWriter
	status int
}

func (w *accessLogWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *accessLogWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap 让 http.ResponseController 能取到真正的 ResponseWriter。
// 没有它，任何依赖 Flush/SetWriteDeadline 的下游（SSE、长连接）都会失效。
func (w *accessLogWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// smallWriteBodyTimeout 是小体积写请求的 body 读取上限。
//
// 针对的是「客户端只发了请求头、body 迟迟不到」这种半开情形——老 WebView 对
// PATCH/PUT 就有这个缺陷。没有上限时，handler 会阻塞在 `json.Decode(r.Body)` 上
// 直到客户端自己放弃（实测 iPhone 精确卡 60s / 120s 才回 400），这段时间里
// 连接与 goroutine 都被白占。
const smallWriteBodyTimeout = 20 * time.Second

// smallBodyLimit 之内才套上面那个超时。上传（附件、导入）的 body 通常远大于此，
// 弱网下读上几分钟是正常的，绝不能一刀切。
const smallBodyLimit = 64 * 1024

// withAccessLog 记录写操作与所有失败的请求。
//
// 存在理由：手机上「点了没反应」时，第一个要回答的问题是**请求到底有没有到服务端**。
// 没有这层日志时，前端一段静默 catch、后端一个 `if err == nil`，两边都不出声，
// 只能靠猜。这里把「方法 + 路径 + 状态码 + UA + 耗时」记下来，一眼能分清三类情况：
//   - 根本没有这条日志            → 请求没发出去（前端/网络/缓存旧页面）
//   - 有日志且 status=200         → 到了、也回了，但服务端没真改（静默失败）
//   - 有日志且 status=401/4xx/5xx → 鉴权或参数问题
//   - 有日志且 dur 长达 60s/120s  → body 没送到，handler 卡在读取上
//
// 读请求成功时**不记**：侧栏列表、转录回放、轮询量大，记了只会把关键行淹掉。
// 查询串只记参数名不记值：`/ws` 的 query 带 token，验证码一类的值也不该落盘。
func withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// WebSocket 升级不套这层：它没有常规的 status 语义，且 query 里带令牌。
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			next.ServeHTTP(w, r)
			return
		}
		isWrite := r.Method != http.MethodGet && r.Method != http.MethodHead
		// 已知长度且很小的写请求：给 body 读取设上限（理由见 smallWriteBodyTimeout）。
		// ContentLength < 0 是 chunked（上传常见），不套，避免误伤大文件。
		if isWrite && r.Body != nil && r.ContentLength >= 0 && r.ContentLength < smallBodyLimit {
			timer := time.AfterFunc(smallWriteBodyTimeout, func() { _ = r.Body.Close() })
			defer timer.Stop()
		}
		lw := &accessLogWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(lw, r)

		status := lw.status
		if status == 0 {
			status = http.StatusOK
		}
		if !isWrite && status < 400 {
			return
		}
		ua := r.UserAgent()
		if len(ua) > 90 {
			ua = ua[:90] + "…"
		}
		keys := make([]string, 0, 4)
		for k := range r.URL.Query() {
			keys = append(keys, k)
		}
		log.Printf("access %s %s query=%v status=%d dur=%s ua=%q",
			r.Method, r.URL.Path, keys, status,
			time.Since(start).Round(time.Millisecond), ua)
	})
}
