package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"improto/weixin"
)

// 微信扫码绑定（ilink 扫码登录）：
//   POST /api/im/weixin/qr/start        申请登录二维码，返回二维码图片（base64 PNG）
//   GET  /api/im/weixin/qr/poll?qrcode= 长轮询扫码状态，confirmed 时返回 bot_token
//
// 拿到的 bot_token 就是微信渠道配置里的 token 字段，用户确认后写入 .security.json 即完成绑定。
// 这两个接口只与微信 ilink 网关通信，不依赖 crush 引擎。

func (a *app) handleWeixinQRStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "只支持 POST", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	cfg := weixin.Config{} // BaseURL 留空 = 官方 ilinkai.weixin.qq.com
	qr, err := cfg.GetBotQRCode(ctx, nil, "")
	if err != nil {
		writeErr(w, "获取登录二维码失败："+err.Error(), http.StatusBadGateway)
		return
	}

	resp := map[string]any{
		"qrcode":     qr.QRCode,
		"qrcode_url": qr.QRCodeImgContent,
	}
	// 后端把二维码短链接渲染成 PNG，前端直接 <img src="data:...">，免去前端二维码库依赖。
	if png, perr := qrcode.Encode(qr.QRCodeImgContent, qrcode.Medium, 300); perr == nil {
		resp["qrcode_png_base64"] = base64.StdEncoding.EncodeToString(png)
	}
	writeJSON(w, resp)
}

func (a *app) handleWeixinQRPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "只支持 GET", http.StatusMethodNotAllowed)
		return
	}
	qrID := strings.TrimSpace(r.URL.Query().Get("qrcode"))
	verify := strings.TrimSpace(r.URL.Query().Get("verify_code"))
	// scaned_but_redirect 时网关把会话挪到别的 IDC：前端把上一次拿到的
	// redirect_host 原样带回来，这里就继续问那台主机（接口保持无状态）。
	host := strings.TrimSpace(r.URL.Query().Get("host"))
	if qrID == "" {
		writeErr(w, "缺少 qrcode", http.StatusBadRequest)
		return
	}

	// ilink 的长轮询会在服务端挂起约 30s 才返回 wait，ctx 必须给足。
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	cfg := weixin.Config{}
	st, err := cfg.GetQRCodeStatusOn(ctx, nil, host, qrID, verify)
	if err != nil {
		writeErr(w, "查询登录状态失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{
		"status":        st.Status,
		"bot_token":     st.BotToken, // 协议层已 NormalizeBotToken，可直接当 Bearer
		"ilink_bot_id":  st.ILinkBotID,
		"baseurl":       st.BaseURL,
		"ilink_user_id": st.ILinkUserID,
		"redirect_host": st.RedirectHost,
	})
}
