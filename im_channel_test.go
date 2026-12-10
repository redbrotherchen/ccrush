package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBuildIMChannelMissingConfig 验证配置不全时报错而不是崩。
//
// 这是常态而非异常：用户可能只配了飞书没配钉钉。buildIMChannel 必须
// 返回带具体缺失字段的错误，界面才能提示「还差什么」。
func TestBuildIMChannelMissingConfig(t *testing.T) {
	cases := []struct {
		name      string
		cfg       imChannelConfig
		wantInErr string
	}{
		{"feishu", imChannelConfig{}, "appId"},
		{"dingtalk", imChannelConfig{"appKey": "x"}, "appSecret"},
		{"wecom", imChannelConfig{"corpId": "c"}, "token"},
		{"qqbot", imChannelConfig{}, "appId"},
		{"weixin", imChannelConfig{}, "token"},
		{"webhook", imChannelConfig{}, "secret"},
		{"unknown", imChannelConfig{"a": "b"}, "未知渠道"},
	}
	for _, c := range cases {
		_, err := buildIMChannel(c.name, c.cfg, http.DefaultClient, "")
		if err == nil {
			t.Fatalf("%s：配置不全却成功了", c.name)
		}
		if !strings.Contains(err.Error(), c.wantInErr) {
			t.Fatalf("%s：错误信息 %q 里没有 %q", c.name, err.Error(), c.wantInErr)
		}
	}
}

// TestBuildIMChannelOK 验证配置齐全时能构造，且渠道名正确。
func TestBuildIMChannelOK(t *testing.T) {
	cases := []struct {
		name string
		cfg  imChannelConfig
	}{
		{"feishu", imChannelConfig{"appId": "a", "appSecret": "b", "verificationToken": "c"}},
		{"dingtalk", imChannelConfig{"appKey": "a", "appSecret": "b"}},
		{"wecom", imChannelConfig{"corpId": "a", "token": "b", "encodingAesKey": "c"}},
		{"qqbot", imChannelConfig{"appId": "a", "appSecret": "b"}},
		{"weixin", imChannelConfig{"token": "a"}},
		{"webhook", imChannelConfig{"secret": "a"}},
	}
	for _, c := range cases {
		ch, err := buildIMChannel(c.name, c.cfg, http.DefaultClient, "")
		if err != nil {
			t.Fatalf("%s：%v", c.name, err)
		}
		if ch.Name() != c.name {
			t.Fatalf("%s：Name() = %q", c.name, ch.Name())
		}
	}
}

// TestIMChannelReplyCapability 验证各渠道的出站能力如实反映。
//
// 关键断言：feishu / wecom / dingtalk 的 Outbound() 必须为 nil。
// 它们是「只能收不能回」——如果这里改成非 nil 却没实现真发送，
// 用户会发了消息等一个永远不来的回复。宁可如实报不支持。
func TestIMChannelReplyCapability(t *testing.T) {
	feishu, _ := buildIMChannel("feishu", imChannelConfig{"appId": "a", "appSecret": "b", "verificationToken": "c"}, http.DefaultClient, "")
	dingtalk, _ := buildIMChannel("dingtalk", imChannelConfig{"clientId": "a", "clientSecret": "b"}, http.DefaultClient, "")
	wecom, _ := buildIMChannel("wecom", imChannelConfig{"corpId": "a", "token": "b", "encodingAesKey": "c"}, http.DefaultClient, "")
	qqbot, _ := buildIMChannel("qqbot", imChannelConfig{"appId": "a", "appSecret": "b"}, http.DefaultClient, "")
	weixin, _ := buildIMChannel("weixin", imChannelConfig{"token": "a"}, http.DefaultClient, "")

	if feishu.Outbound() != nil {
		t.Error("feishu 尚未实现发送，Outbound 应为 nil")
	}
	if dingtalk.Outbound() == nil {
		t.Error("dingtalk 已改用 Stream Mode（session_webhook 回复），Outbound 不该为 nil")
	}
	if wecom.Outbound() != nil {
		t.Error("wecom 尚未实现发送，Outbound 应为 nil")
	}
	if qqbot.Outbound() == nil {
		t.Error("qqbot 有发送实现，Outbound 不该为 nil")
	}
	if weixin.Outbound() == nil {
		t.Error("weixin 有发送实现，Outbound 不该为 nil")
	}
}

// TestWebhookOutboundNilWithoutURL 验证 webhook 没配 url 时不能回复。
//
// 「能收但回不去」和「没配 url」是两件事：前者是渠道能力限制，
// 后者是用户漏填。都不该假装能发。
func TestWebhookOutboundNilWithoutURL(t *testing.T) {
	ch, err := buildIMChannel("webhook", imChannelConfig{"secret": "s"}, http.DefaultClient, "")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if ch.Outbound() != nil {
		t.Fatal("没配 url 时 Outbound 应为 nil")
	}

	ch2, err := buildIMChannel("webhook", imChannelConfig{"secret": "s", "url": "http://127.0.0.1:1/hook"}, http.DefaultClient, "")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if ch2.Outbound() == nil {
		t.Fatal("配了 url 时 Outbound 不该为 nil")
	}
}

// TestChannelConfigTrimsSpace 验证配置值去空白。
//
// 用户在界面里复制粘贴凭据，尾部带空格是高频事故——
// 不去空白会导致签名校验莫名其妙失败。
func TestChannelConfigTrimsSpace(t *testing.T) {
	cfg := imChannelConfig{"appId": "  a  ", "empty": "   "}
	if got := cfg.get("appId"); got != "a" {
		t.Fatalf("get = %q", got)
	}
	if got := cfg.get("empty"); got != "" {
		t.Fatalf("空白值应返回空串，got %q", got)
	}
	if m := cfg.missing([]string{"appId", "empty"}); len(m) != 1 || m[0] != "empty" {
		t.Fatalf("missing = %v；期望只有 empty", m)
	}
}

// TestWeixinOutboundErrorTranslation 验证微信的错误被翻译成人话。
//
// 微信的 -14 / -2 是很具体的语义（context_token 过期 / 配额用尽），
// 直接把原始错误码抛给用户等于没提示。
func TestWeixinOutboundErrorTranslation(t *testing.T) {
	ch, _ := buildIMChannel("weixin", imChannelConfig{"token": "t"}, http.DefaultClient, "")
	out := ch.Outbound()
	if out == nil {
		t.Fatal("weixin Outbound 不该为 nil")
	}
	// 没有 context_token 直接发，必然报 ErrMissingContextToken。
	err := out.Send(t.Context(), "peer-no-token", "你好")
	if err == nil {
		t.Fatal("没有 context_token 却发送成功了")
	}
	if !strings.Contains(err.Error(), "context_token") {
		t.Fatalf("错误信息没提 context_token：%v", err)
	}
}

// TestContainsErr 验证错误匹配能穿透包装。
func TestContainsErr(t *testing.T) {
	if containsErr(nil, nil) {
		t.Fatal("两个 nil 没有可匹配项，应返回 false")
	}
	if containsErr(errString("boom"), nil) {
		t.Fatal("target 为 nil 时没有匹配目标，应返回 false")
	}
	if !containsErr(errString("wrap: boom"), errString("boom")) {
		t.Fatal("应识别被包装的错误")
	}
	if containsErr(errString("other"), errString("boom")) {
		t.Fatal("不该误匹配")
	}
}

// TestQQBotAndWeixinHandlersRejectHTTP 验证 WS/长轮询渠道的 HTTP 入口明确报 501。
//
// 这两条路由存在只是为了「路由不缺」，语义上它们不接受 HTTP 回调。
// 返回 501 比 404 更有信息量：说明渠道是对的，只是传输方式不同。
func TestQQBotAndWeixinHandlersRejectHTTP(t *testing.T) {
	qq, _ := buildIMChannel("qqbot", imChannelConfig{"appId": "a", "appSecret": "b"}, http.DefaultClient, "")
	wx, _ := buildIMChannel("weixin", imChannelConfig{"token": "a"}, http.DefaultClient, "")

	for name, h := range map[string]http.HandlerFunc{
		"qqbot":  qq.Handler(func(imInbound) {}),
		"weixin": wx.Handler(func(imInbound) {}),
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/im/hook/"+name, strings.NewReader("{}"))
		h(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s：状态码 %d，期望 501", name, rec.Code)
		}
	}
}

// errString 是最简单的 error 实现（测试用）。
type errString string

func (e errString) Error() string { return string(e) }
