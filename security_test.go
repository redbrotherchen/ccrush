package main

import (
	"os"
	"path/filepath"
	"testing"
)

func newTestSecurity(t *testing.T) *securityStore {
	t.Helper()
	dir := t.TempDir()
	return newSecurityStore(dir)
}

// 保存之后能读回真值，但回给浏览器的只有掩码。
func TestSecuritySaveAndMask(t *testing.T) {
	s := newTestSecurity(t)
	if err := s.merge(securityFile{
		"feishu": {"appId": "cli_abc", "appSecret": "verysecret1234"},
	}); err != nil {
		t.Fatalf("merge: %v", err)
	}

	if got := s.get("feishu", "appSecret"); got != "verysecret1234" {
		t.Fatalf("真值应可内部读取，得到 %q", got)
	}
	m := s.masked()
	if m["feishu"]["appSecret"] != "****1234" {
		t.Fatalf("应掩码成尾四位，得到 %q", m["feishu"]["appSecret"])
	}
	// 非密钥字段也一律掩码：规则简单一致，不靠调用方标注哪个是 secret。
	if m["feishu"]["appId"] == "cli_abc" {
		t.Fatal("掩码结果里不该出现任何真值")
	}
}

// 掩码值提交回来表示「这一项没改」，必须保留原值——这是幂等保存的核心。
func TestSecurityMaskedValueIsNoop(t *testing.T) {
	s := newTestSecurity(t)
	_ = s.merge(securityFile{"weixin": {"token": "bearer-token-abcd", "baseUrl": "https://x"}})

	// 用户只改了 baseUrl，token 带着掩码一起提交
	if err := s.merge(securityFile{
		"weixin": {"token": "****abcd", "baseUrl": "https://y"},
	}); err != nil {
		t.Fatalf("merge: %v", err)
	}

	if got := s.get("weixin", "token"); got != "bearer-token-abcd" {
		t.Fatalf("掩码值不该覆盖真值，得到 %q", got)
	}
	if got := s.get("weixin", "baseUrl"); got != "https://y" {
		t.Fatalf("真值应被更新，得到 %q", got)
	}
}

// 与现有值不匹配的掩码是脏数据，丢掉而不是存进去。
func TestSecurityForeignMaskRejected(t *testing.T) {
	s := newTestSecurity(t)
	_ = s.merge(securityFile{"qqbot": {"appSecret": "realsecret9999"}})
	_ = s.merge(securityFile{"qqbot": {"appSecret": "****zzzz"}})

	if got := s.get("qqbot", "appSecret"); got != "realsecret9999" {
		t.Fatalf("不匹配的掩码不该覆盖真值，得到 %q", got)
	}
}

// 空串表示主动清空。
func TestSecurityEmptyClears(t *testing.T) {
	s := newTestSecurity(t)
	_ = s.merge(securityFile{"dingtalk": {"appKey": "k", "appSecret": "s"}})
	_ = s.merge(securityFile{"dingtalk": {"appSecret": ""}})

	if got := s.get("dingtalk", "appSecret"); got != "" {
		t.Fatalf("空串应清空该项，得到 %q", got)
	}
	if got := s.get("dingtalk", "appKey"); got != "k" {
		t.Fatalf("未提交的项应保留，得到 %q", got)
	}
}

// 文件权限必须是 0600，否则同机其他用户能读到全部凭据。
func TestSecurityFilePerm0600(t *testing.T) {
	dir := t.TempDir()
	s := newSecurityStore(dir)
	if err := s.merge(securityFile{"webhook": {"secret": "abc12345"}}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, ".security.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("权限应为 0600，得到 %o", perm)
	}
}

// 重启后凭据还在（load 读得回来）。
func TestSecurityPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	s1 := newSecurityStore(dir)
	_ = s1.merge(securityFile{"wecom": {"corpId": "ww123", "token": "tok"}})

	s2 := newSecurityStore(dir)
	if got := s2.get("wecom", "corpId"); got != "ww123" {
		t.Fatalf("重启后应读回 corpId，得到 %q", got)
	}
	if got := s2.get("wecom", "token"); got != "tok" {
		t.Fatalf("重启后应读回 token，得到 %q", got)
	}
}

// 提交空渠道不该在文件里留下空对象。
func TestSecurityEmptyChannelDropped(t *testing.T) {
	s := newTestSecurity(t)
	_ = s.merge(securityFile{"feishu": {"appId": "a"}})
	_ = s.merge(securityFile{"feishu": {"appId": ""}})

	if got := s.channel("feishu"); len(got) != 0 {
		t.Fatalf("清空后渠道应消失，得到 %v", got)
	}
}

func TestIsMasked(t *testing.T) {
	cases := map[string]bool{
		"****abcd": true,
		"****a":    true,
		"****":     false, // 没有尾字符，不当掩码
		"****abcde": false, // 超过四位
		"realval":  false,
		"":         false,
	}
	for in, want := range cases {
		if got := isMasked(in); got != want {
			t.Errorf("isMasked(%q)=%v，期望 %v", in, got, want)
		}
	}
}
