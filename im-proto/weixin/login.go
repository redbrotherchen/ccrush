package weixin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// NormalizeBotToken 归一化 confirmed 下发的登录 token。
//
// 实测（2026-12-12 对照 DSH dsh-im-connect 同协议绑定成功的凭据）：
// ilink 的 bot_token 本身就是 `accountId@im.bot:secret` 复合串，
// **不需要**再把 ilink_bot_id 拼在前面。历史版本曾拼成
// `accountId:accountId@im.bot:secret`（重复前缀），服务端认证直接
// errcode=-14，这是 ccrush「扫了码也绑不上」的头号根因。
// 这里做防御性折叠，覆盖两种脏形态（都实测于 ccrush 旧版拼法）：
// A `id@im.bot:id@im.bot:secret`（整段前缀重复）、B `id:id@im.bot:secret`
// （裸 accountId 叠层）。干净的复合串与裸 secret 原样返回；空串返回空。
func NormalizeBotToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return token
	}
	const sep = "@im.bot:"
	// 形态 A：`id@im.bot:id@im.bot:secret`（整段前缀重复——旧前端拼法留下的脏值）。
	if i := strings.Index(token, sep); i > 0 && strings.HasPrefix(token[i+len(sep):], token[:i]+sep) {
		return token[i+len(sep):]
	}
	// 形态 B：`id:id@im.bot:secret`（裸 accountId 又贴了一层）。
	if j := strings.IndexByte(token, ':'); j > 0 && strings.HasPrefix(token[j+1:], token[:j]+sep) {
		return token[j+1:]
	}
	return token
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
	if err := c.doQR(ctx, client, "", http.MethodPost, path, body, &out); err != nil {
		return QRCode{}, err
	}
	return out, nil
}

// GetQRCodeStatus 长轮询一张二维码的扫码状态。verifyCode 仅在 need_verifycode 时有值。
//
// 长轮询在服务端挂起约 30s 才返回 wait，调用方的 http.Client 超时应 > 35s。
// host 非空时轮询改打到该主机（scaned_but_redirect 场景：扫码后网关会把会话
// 重定向到用户所属 IDC，继续问默认主机永远拿不到 confirmed——旧实现完全忽略
// redirect_host，这就是「扫码后一直不确认」的第二根因）。
func (c Config) GetQRCodeStatus(ctx context.Context, client *http.Client, qrcode, verifyCode string) (QRStatus, error) {
	return c.GetQRCodeStatusOn(ctx, client, "", qrcode, verifyCode)
}

// GetQRCodeStatusOn 同 GetQRCodeStatus，但可覆盖轮询主机（redirect_host）。
func (c Config) GetQRCodeStatusOn(ctx context.Context, client *http.Client, host, qrcode, verifyCode string) (QRStatus, error) {
	qrcode = strings.TrimSpace(qrcode)
	if qrcode == "" {
		return QRStatus{}, fmt.Errorf("weixin: qrcode 为空")
	}
	path := "ilink/bot/get_qrcode_status?qrcode=" + url.QueryEscape(qrcode)
	if v := strings.TrimSpace(verifyCode); v != "" {
		path += "&verify_code=" + url.QueryEscape(v)
	}
	var out QRStatus
	if err := c.doQR(ctx, client, strings.TrimSpace(host), http.MethodGet, path, nil, &out); err != nil {
		return QRStatus{}, err
	}
	// 归一化放在协议层，任何调用方拿到的 bot_token 都可直接作 Bearer 用。
	out.BotToken = NormalizeBotToken(out.BotToken)
	return out, nil
}

// PollLoginStatus 跟随扫码状态机：处理 scaned_but_redirect（切主机继续轮询），
// 直到出终态（confirmed / expired / verify_code_blocked）或 ctx 结束。
//
// onStatus 每轮回调（可为 nil），便于上层把 scaned / need_verifycode 透给 UI。
// 返回最后一跳的状态；redirect 次数有上限，防网关异常时打转。
func (c Config) PollLoginStatus(ctx context.Context, client *http.Client, qrcode string, onStatus func(QRStatus)) (QRStatus, error) {
	host := ""
	var last QRStatus
	for hops := 0; hops < 5; hops++ {
		st, err := c.GetQRCodeStatusOn(ctx, client, host, qrcode, "")
		if err != nil {
			return last, err
		}
		last = st
		if onStatus != nil {
			onStatus(st)
		}
		switch st.Status {
		case "scaned_but_redirect":
			if h := strings.TrimSpace(st.RedirectHost); h != "" {
				host = h
				continue
			}
			// 没给主机就继续问原主机。
			continue
		case "confirmed", "binded_redirect", "expired", "verify_code_blocked":
			return st, nil
		}
	}
	return last, nil
}

// doQR 发一个带 query 的请求到 ilink 网关。host 非空时覆盖默认网关主机
// （scaned_but_redirect 场景），它可能只给主机名，补上 https:// 方案。
//
// 与 post 的区别：这里的 path 自带查询串，必须原样拼到 URL 上——post 用 path.Join
// 会把 ?query 当路径吃掉。登录前没有 token，所以不带 Authorization / X-WECHAT-UIN；
// 实测只带 App-Id + ClientVersion 两个头即可（少了会静默 404）。
func (c Config) doQR(ctx context.Context, client *http.Client, host, method, pathWithQuery string, body any, out any) error {
	base := c.baseURL()
	if h := strings.TrimSpace(host); h != "" {
		if !strings.HasPrefix(h, "http://") && !strings.HasPrefix(h, "https://") {
			h = "https://" + h
		}
		base = strings.TrimRight(h, "/")
	}
	u := base + "/" + strings.TrimLeft(pathWithQuery, "/")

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
