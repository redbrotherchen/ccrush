// IM 相关的 HTTP 端点。
//
//	GET  /api/im/status   桥接状态（渠道、是否可回复、在途轮次、错误）
//	POST /api/im/start    启动桥接
//	POST /api/im/stop     停止桥接
//	POST /api/im/reload   按当前 .security.json 重建渠道（保存凭据后调用）
//	*    /api/im/hook/{channel}  各渠道的事件回调入口
//
// 回调入口是 `/api/im/hook/{channel}` 而不是 `/api/im/{channel}`：后者会和
// status/start/stop/reload 抢同一个前缀，得在 handler 里做特判。分开更清楚，
// 也让「哪些路径是控制面、哪些是数据面」一眼可分。
package main

import (
	"log"
	"net/http"
	"strings"
)

// handleIMStatus 返回桥接状态。
func (a *app) handleIMStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "只支持 GET", http.StatusMethodNotAllowed)
		return
	}
	if a.im == nil {
		writeErr(w, "IM 桥未初始化", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, a.im.Describe())
}

// handleIMControl 处理 start / stop / reload。
func (a *app) handleIMControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "只支持 POST", http.StatusMethodNotAllowed)
		return
	}
	if a.im == nil {
		writeErr(w, "IM 桥未初始化", http.StatusServiceUnavailable)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/start"):
		a.im.Start()
		log.Printf("IM：通过接口启动桥接")
	case strings.HasSuffix(r.URL.Path, "/stop"):
		a.im.Stop()
		log.Printf("IM：通过接口停止桥接")
	case strings.HasSuffix(r.URL.Path, "/reload"):
		// 保存凭据之后必须重建：渠道是启动时按凭据构造的，
		// 不重建的话新填的 appId 永远不会生效。
		a.im.Reload()
		log.Printf("IM：通过接口重建渠道")
	default:
		writeErr(w, "未知操作", http.StatusNotFound)
		return
	}
	writeJSON(w, a.im.Describe())
}

// handleIMHook 是各渠道的事件回调入口。
//
// 注意：这里的 handler 由渠道自己提供（签名校验、解密都在里面），
// 本函数只负责按 channel 段找到它。渠道未启用时返回 404——**不能用 503**：
// IM 平台看到 5xx 会重试，而「没配这个渠道」是确定性状态，重试没有意义。
func (a *app) handleIMHook(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/im/hook/")
	name = strings.Trim(strings.ToLower(name), "/")
	if name == "" {
		writeErr(w, "缺少渠道名", http.StatusBadRequest)
		return
	}
	if a.im == nil {
		writeErr(w, "IM 桥未初始化", http.StatusServiceUnavailable)
		return
	}
	h := a.im.Handler(name)
	if h == nil {
		writeErr(w, "该渠道未启用", http.StatusNotFound)
		return
	}
	// 桥停止时，HTTP 回调渠道也不再接收/处理消息（长连接渠道已由
	// imBridge.accept 拦住）。不然界面显示「已停止」而平台仍在推消息进来。
	// 用 4xx 而不是 5xx：IM 平台对 5xx 会重试，而「桥已停止」是确定性状态。
	if !a.im.Running() {
		writeErr(w, "消息桥未运行", http.StatusConflict)
		return
	}
	h(w, r)
}
