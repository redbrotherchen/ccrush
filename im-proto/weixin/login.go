package weixin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 扫码登录：ilink 网关走「请求二维码 → 长轮询状态 → confirmed 拿 bot_token」的流程。
// 拿到的 bot_token 就是本包 Config.Token（Bearer），后续 getupdates/sendmessage 直接复用。
// 协议对齐官方 @tencent-weixin/openclaw-weixin（get_bot_qrcode / get_qrcode_status）。

// DefaultBotType 是 get_bot_qrcode 的 bot_type（个人微信 bot 通道固定 3）。
const DefaultBotType = "3"

// QRCode 是 get_bot_qrcode 的返回。
type QRCode struct {
	// QRCode 是登录会话 id，轮询状态时必须带上。
	QRCode string `json:"qrcode"`
	// QRCodeImgContent 是二维码内容（一个短链接），需在本地渲染成二维码图片。
	QRCodeImgContent string `json:"qrcode_img_content"`
	Ret              int    `json:"ret"`
}

// QRStatus 是 get_qrcode_status 的返回。
type QRStatus struct {
	Ret    int    `json:"ret"`
	Status string `json:"status"` // wait / scaned / confirmed / expired / scaned_but_redirect / need_verifycode / verify_code_blocked / binded_redirect
	// BotToken 在 status=confirmed 时下发，就是 Config.Token。
	BotToken   string `json:"bot_token"`
	ILinkBotID string `json:"ilink_bot_id"`
	BaseURL    string `json:"baseurl"`
	ILinkUserID string `json:"ilink_user_id"`
	// RedirectHost 在 status=scaned_but_redirect 时给新的轮询主机。
	RedirectHost string `json:"redirect_host"`
}

// GetBotQRCode 请求一张登录二维码（登录前无需 token）。
func (c Config) GetBotQRCode(ctx context.Context, client *http.Client, botType string) (QRCode, error) {
	botType = strings.TrimSpace(botType)
	if botType == "" {
		botType = DefaultBotType
	}
	var out QRCode
	path := "ilink/bot/get_bot_qrcode?bot_type=" + botType
	body := map[string]any{"local_token_list": []string{}}
	if err := c.doQR(ctx, client, http.MethodPost, path, body, &out); err != nil {
		return QRCode{}, err
	}
	return out, nil
}

// GetQRCodeStatus 长轮询一张二维码的扫码状态。verifyCode 仅在 need_verifycode 时有值。
//
// 长轮询在服务端挂起约 30s 才返回 wait，调用方的 http.Client 超时应 > 35s。
func (c Config) GetQRCodeStatus(ctx context.Context, client *http.Client, qrcode, verifyCode string) (QRStatus, error) {
	qrcode = strings.TrimSpace(qrcode)
	if qrcode == "" {
		return QRStatus{}, fmt.Errorf("weixin: qrcode 为空")
	}
	path := "ilink/bot/get_qrcode_status?qrcode=" + qrcode
	if v := strings.TrimSpace(verifyCode); v != "" {
		path += "&verify_code=" + v
	}
	var out QRStatus
	if err := c.doQR(ctx, client, http.MethodGet, path, nil, &out); err != nil {
		return QRStatus{}, err
	}
	return out, nil
}

// doQR 发一个带 query 的请求到 ilink 网关。
//
// 与 post 的区别：这里的 path 自带查询串，必须原样拼到 URL 上——post 用 path.Join
// 会把 ?query 当路径吃掉。登录前没有 token，所以不带 Authorization / X-WECHAT-UIN；
// 实测只带 App-Id + ClientVersion 两个头即可（少了会静默 404）。
func (c Config) doQR(ctx context.Context, client *http.Client, method, pathWithQuery string, body any, out any) error {
	u := strings.TrimRight(c.baseURL(), "/") + "/" + strings.TrimLeft(pathWithQuery, "/")

	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("iLink-App-Id", iLinkAppID)
	req.Header.Set("iLink-App-ClientVersion", strconv.Itoa(iLinkClientVersion))
	if client == nil {
		client = &http.Client{Timeout: 40 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("weixin qr %s: %w", pathWithQuery, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("weixin qr %s: http %d %s", pathWithQuery, resp.StatusCode, truncate(string(raw), 200))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("weixin qr %s: 解析失败 %s", pathWithQuery, truncate(string(raw), 200))
		}
	}
	return nil
}
