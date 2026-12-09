package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccrush/internal/crushapi"
)

// TestIMSessionStorePutGet 验证基本的存取。
func TestIMSessionStorePutGet(t *testing.T) {
	dir := t.TempDir()
	s := newIMSessionStore(dir)

	if _, ok := s.Get("feishu", "user1"); ok {
		t.Fatal("空存储不该有映射")
	}

	if err := s.Put("feishu", "user1", "sess-abc", "IM feishu · user1"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	sid, ok := s.Get("feishu", "user1")
	if !ok || sid != "sess-abc" {
		t.Fatalf("Get = %q, %v；期望 sess-abc, true", sid, ok)
	}
}

// TestIMSessionStoreIsolatesChannels 验证不同渠道的同名 peer 不互相覆盖。
//
// 这是真实风险：飞书的 open_id 和 QQ 的 openid 都是不透明串，理论上可能撞。
// key 里必须带渠道前缀。
func TestIMSessionStoreIsolatesChannels(t *testing.T) {
	s := newIMSessionStore(t.TempDir())
	_ = s.Put("feishu", "same-id", "sess-feishu", "")
	_ = s.Put("qqbot", "same-id", "sess-qq", "")

	if sid, _ := s.Get("feishu", "same-id"); sid != "sess-feishu" {
		t.Fatalf("feishu 的映射被污染：%q", sid)
	}
	if sid, _ := s.Get("qqbot", "same-id"); sid != "sess-qq" {
		t.Fatalf("qqbot 的映射被污染：%q", sid)
	}
	if s.Len() != 2 {
		t.Fatalf("应有 2 条映射，实际 %d", s.Len())
	}
}

// TestIMSessionStoreSurvivesReload 验证落盘后重新加载还在。
//
// 这是「IM 对端不失忆」的核心保证：进程重启后同一个用户还是同一个会话。
func TestIMSessionStoreSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	s1 := newIMSessionStore(dir)
	if err := s1.Put("weixin", "peer42", "sess-xyz", "IM weixin · peer42"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	s2 := newIMSessionStore(dir)
	sid, ok := s2.Get("weixin", "peer42")
	if !ok || sid != "sess-xyz" {
		t.Fatalf("重载后丢了映射：%q, %v", sid, ok)
	}
}

// TestIMSessionStoreDelete 验证删除（会话失效时用）。
func TestIMSessionStoreDelete(t *testing.T) {
	s := newIMSessionStore(t.TempDir())
	_ = s.Put("feishu", "u", "sess-1", "")
	if err := s.Delete("feishu", "u"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := s.Get("feishu", "u"); ok {
		t.Fatal("删除后仍能取到")
	}
	// 删不存在的条目不该报错——调用方在「旧 id 失效」路径上会无条件调它。
	if err := s.Delete("feishu", "never-existed"); err != nil {
		t.Fatalf("删不存在的条目报错了：%v", err)
	}
}

// TestIMSessionStorePutEmptyDeletes 验证空 sessionID 等于删除。
func TestIMSessionStorePutEmptyDeletes(t *testing.T) {
	s := newIMSessionStore(t.TempDir())
	_ = s.Put("feishu", "u", "sess-1", "")
	_ = s.Put("feishu", "u", "", "")
	if _, ok := s.Get("feishu", "u"); ok {
		t.Fatal("空 sessionID 应删除映射")
	}
}

// TestIMSessionStoreDescribe 验证按渠道计数（不泄露 peer id）。
func TestIMSessionStoreDescribe(t *testing.T) {
	s := newIMSessionStore(t.TempDir())
	_ = s.Put("feishu", "a", "s1", "")
	_ = s.Put("feishu", "b", "s2", "")
	_ = s.Put("weixin", "c", "s3", "")

	d := s.Describe()
	if d["feishu"] != 2 || d["weixin"] != 1 {
		t.Fatalf("Describe = %v；期望 feishu=2 weixin=1", d)
	}
	// 输出里不该出现任何 peer id。
	for k := range d {
		if k == "a" || k == "b" || k == "c" {
			t.Fatalf("Describe 泄露了 peer id：%v", d)
		}
	}
}

// TestIMSessionStorePrune 验证过期清理。
func TestIMSessionStorePrune(t *testing.T) {
	s := newIMSessionStore(t.TempDir())
	_ = s.Put("feishu", "old", "s1", "")
	// 手工把 UpdatedAt 改早（没有导出的 setter，直接改内部字段）。
	s.mu.Lock()
	e := s.data[imSessionKey("feishu", "old")]
	e.UpdatedAt = time.Now().Add(-48 * time.Hour)
	s.data[imSessionKey("feishu", "old")] = e
	s.mu.Unlock()

	_ = s.Put("feishu", "new", "s2", "")

	if n := s.Prune(time.Now().Add(-24 * time.Hour)); n != 1 {
		t.Fatalf("Prune 删了 %d 条，期望 1", n)
	}
	if _, ok := s.Get("feishu", "old"); ok {
		t.Fatal("旧映射没被清理")
	}
	if _, ok := s.Get("feishu", "new"); !ok {
		t.Fatal("新映射被误删")
	}
}

// TestIMSessionStoreFilePermissions 验证文件权限不含凭据但可读。
//
// 这里刻意是 0644 而不是 0600：文件里只有会话 id，没有 secret。
// 与 .security.json 的 0600 形成对照。
func TestIMSessionStoreFilePermissions(t *testing.T) {
	dir := t.TempDir()
	s := newIMSessionStore(dir)
	_ = s.Put("feishu", "u", "sess-1", "")

	info, err := os.Stat(filepath.Join(dir, ".im-sessions.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("权限 = %o，期望 644", perm)
	}
}

// TestCollectNewAssistantText 验证只取本轮新增的 assistant 文本。
func TestCollectNewAssistantText(t *testing.T) {
	msgs := []crushapi.Message{
		{ID: "m1", Role: "user", Parts: []crushapi.MessagePart{textPart("旧提问")}},
		{ID: "m2", Role: "assistant", Parts: []crushapi.MessagePart{textPart("旧回答")}},
		{ID: "m3", Role: "user", Parts: []crushapi.MessagePart{textPart("新提问")}},
		{ID: "m4", Role: "assistant", Parts: []crushapi.MessagePart{textPart("新回答")}},
	}

	got := collectNewAssistantText(msgs, "m2")
	if got != "新回答" {
		t.Fatalf("got %q；期望 \"新回答\"", got)
	}
}

// TestCollectNewAssistantTextSkipsNonAssistant 验证 user/tool 消息不被当成回复。
func TestCollectNewAssistantTextSkipsNonAssistant(t *testing.T) {
	msgs := []crushapi.Message{
		{ID: "m1", Role: "user", Parts: []crushapi.MessagePart{textPart("提问")}},
		{ID: "m2", Role: "tool", Parts: []crushapi.MessagePart{textPart("工具输出")}},
		{ID: "m3", Role: "assistant", Parts: []crushapi.MessagePart{textPart("回答")}},
		{ID: "m4", Role: "user", Parts: []crushapi.MessagePart{textPart("又问")}},
	}
	got := collectNewAssistantText(msgs, "m0-not-found")
	if got != "回答" {
		t.Fatalf("got %q；期望只有 \"回答\"", got)
	}
}

// TestCollectNewAssistantTextJoins 验证多条 assistant 消息用空行拼接。
func TestCollectNewAssistantTextJoins(t *testing.T) {
	msgs := []crushapi.Message{
		{ID: "m1", Role: "assistant", Parts: []crushapi.MessagePart{textPart("第一段")}},
		{ID: "m2", Role: "assistant", Parts: []crushapi.MessagePart{textPart("第二段")}},
	}
	got := collectNewAssistantText(msgs, "")
	if got != "第一段\n\n第二段" {
		t.Fatalf("got %q", got)
	}
}

// TestCollectNewAssistantTextEmpty 验证没有文本时返回空串（调用方据此不发消息）。
func TestCollectNewAssistantTextEmpty(t *testing.T) {
	msgs := []crushapi.Message{
		{ID: "m1", Role: "assistant", Parts: []crushapi.MessagePart{textPart("   ")}},
	}
	if got := collectNewAssistantText(msgs, ""); got != "" {
		t.Fatalf("空白文本应返回空串，got %q", got)
	}
}

// TestTruncateRunes 验证按字符截断，不切断多字节字符。
func TestTruncateRunes(t *testing.T) {
	// 每个汉字 3 字节；按字节截断会产生非法 UTF-8。
	s := "中文测试内容很长"
	got := truncateRunes(s, 4)
	if got != "中文测试…" {
		t.Fatalf("got %q；期望 \"中文测试…\"", got)
	}
	// 长度不足时不截断、不加省略号。
	if got := truncateRunes("短", 10); got != "短" {
		t.Fatalf("got %q", got)
	}
	// 边界：max<=0 返回空。
	if got := truncateRunes("abc", 0); got != "" {
		t.Fatalf("got %q", got)
	}
}

// TestShortPeer 验证对端 id 脱敏。
func TestShortPeer(t *testing.T) {
	if got := shortPeer("abc"); got != "abc" {
		t.Fatalf("短 id 不该被截：%q", got)
	}
	long := "ou_1234567890abcdef"
	got := shortPeer(long)
	if len([]rune(got)) >= len(long) {
		t.Fatalf("长 id 应缩短，got %q", got)
	}
	if got != "ou_1…cdef" {
		t.Fatalf("got %q；期望 ou_1…cdef", got)
	}
}

// TestShortPeerOddLength 验证奇数长度也不 panic（曾担心索引越界）。
func TestShortPeerOddLength(t *testing.T) {
	for n := 0; n <= 20; n++ {
		s := make([]byte, n)
		for i := range s {
			s[i] = 'a'
		}
		_ = shortPeer(string(s))
	}
}

// textPart 构造一个 text part（测试用）。
func textPart(s string) crushapi.MessagePart {
	return crushapi.MessagePart{
		Type: "text",
		Data: []byte(`{"text":` + quoteJSON(s) + `}`),
	}
}

// quoteJSON 是极简的 JSON 字符串转义（测试里只处理这几段中文与空格）。
func quoteJSON(s string) string {
	out := make([]byte, 0, len(s)+2)
	out = append(out, '"')
	for _, r := range s {
		switch r {
		case '"':
			out = append(out, '\\', '"')
		case '\\':
			out = append(out, '\\', '\\')
		case '\n':
			out = append(out, '\\', 'n')
		default:
			out = append(out, []byte(string(r))...)
		}
	}
	out = append(out, '"')
	return string(out)
}
