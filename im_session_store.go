// IM 对端与 crush 会话的映射。
//
// 【为什么一个对端一个会话】
// IM 是「按人分线程」的：张三点进来的上下文不该和李四混在一起。而 crush 的
// 会话本身就是独立上下文单元，所以最自然的映射就是 **一个 IM 对端 = 一个
// crush 会话**，key 用 `channel + peer`。
//
// 【为什么要落盘】
// crush 的会话 ID 会随 workspace 重建而失效（重启后 workspace id 就变了），
// 但会话本身存在 crush 的 SQLite 里。ccrush 重启、或者 crush 重启后，如果
// 映射只在内存里，同一个对端就会被当成新用户、重新开一个空会话——用户视角
// 是「聊了半天，它突然失忆了」。所以这份映射必须持久化。
//
// 【为什么不放 state.json / .security.json】
// state.json 是界面偏好，.security.json 是凭据（0600）。这份映射既不是凭据、
// 也不该跟界面状态一起被前端改，单独一个 `.im-sessions.json`。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// imSessionFile 是落盘结构。
//
// 外层 key 是 `channel:peer`，值带 title/时间戳便于界面上看懂「这是谁」，
// 也便于过期清理。
type imSessionFile map[string]imSessionEntry

// imSessionEntry 是一个已建立的映射。
type imSessionEntry struct {
	// SessionID 是 crush 的会话 id。
	//
	// 注意它**不保证长期有效**：workspace 重建后旧 id 会 404。所以取用时要
	// 允许「用旧 id 失败 → 清掉 → 重建」，不能假设它永远对。
	SessionID string `json:"session_id"`
	// Title 是会话标题，首次创建时写进 crush，便于 TUI/web 里认出这是谁。
	Title string `json:"title,omitempty"`
	// CreatedAt / UpdatedAt 用于展示与清理。
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// imSessionStore 是映射的并发安全容器。
type imSessionStore struct {
	mu   sync.Mutex
	path string
	data imSessionFile
	// dataDir 是同目录下其它 IM 状态文件（如 weixin context_token）的落盘位置。
	dataDir string
}

// newIMSessionStore 加载（或初始化）映射文件。
func newIMSessionStore(dataDir string) *imSessionStore {
	s := &imSessionStore{
		path:    filepath.Join(dataDir, ".im-sessions.json"),
		data:    imSessionFile{},
		dataDir: dataDir,
	}
	s.load()
	return s
}

// imSessionKey 拼出映射的 key。用 `:` 分隔，因为渠道名和 peer id 里都不会有它。
func imSessionKey(channel, peer string) string {
	return strings.ToLower(strings.TrimSpace(channel)) + ":" + strings.TrimSpace(peer)
}

// load 从磁盘读。解析失败只记为空——映射丢了可以重建（代价是丢上下文），
// 但它不该阻止应用启动。
func (s *imSessionStore) load() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var f imSessionFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return
	}
	if f != nil {
		s.data = f
	}
}

// saveLocked 原子落盘。调用方必须持有锁。
//
// 权限用 0644：这里只有会话 id，不含任何凭据，不需要 .security.json 那种 0600。
func (s *imSessionStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Get 取某个对端的会话 id。第二个返回值为 false 表示还没有映射。
func (s *imSessionStore) Get(channel, peer string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.data[imSessionKey(channel, peer)]
	if !ok || e.SessionID == "" {
		return "", false
	}
	return e.SessionID, true
}

// Put 记录（或覆盖）映射。sessionID 为空视为删除。
func (s *imSessionStore) Put(channel, peer, sessionID, title string) error {
	key := imSessionKey(channel, peer)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(sessionID) == "" {
		if _, ok := s.data[key]; !ok {
			return nil
		}
		delete(s.data, key)
		return s.saveLocked()
	}
	old, existed := s.data[key]
	created := now
	if existed && !old.CreatedAt.IsZero() {
		created = old.CreatedAt
	}
	s.data[key] = imSessionEntry{
		SessionID: sessionID,
		Title:     title,
		CreatedAt: created,
		UpdatedAt: now,
	}
	return s.saveLocked()
}

// Delete 清掉某个对端的映射。会话 id 失效时用它，下一次会自动重建。
func (s *imSessionStore) Delete(channel, peer string) error {
	return s.Put(channel, peer, "", "")
}

// Describe 返回可读的映射摘要（渠道 → 对端数量），给状态接口用。
//
// 只给数量不给 peer id：peer id 是对方的身份标识，没必要出现在状态输出里。
func (s *imSessionStore) Describe() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for key := range s.data {
		i := strings.IndexByte(key, ':')
		if i <= 0 {
			continue
		}
		out[key[:i]]++
	}
	return out
}

// Len 返回映射总数。
func (s *imSessionStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}

// Prune 删除 UpdatedAt 早于 cutoff 的映射，返回删掉的条数。
//
// 用途：一个对端长期不说话了，留着它的会话 id 只是占地方。
// 注意 prune 只影响本文件的记录，不动 crush 里的会话数据。
func (s *imSessionStore) Prune(cutoff time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for k, e := range s.data {
		if e.UpdatedAt.Before(cutoff) {
			delete(s.data, k)
			removed++
		}
	}
	if removed > 0 {
		if err := s.saveLocked(); err != nil {
			return 0
		}
	}
	return removed
}

// pathForLog 返回路径，给日志与状态接口用。
func (s *imSessionStore) pathForLog() string {
	return s.path
}

// Keys 返回排序后的 key 列表（仅用于测试与诊断）。
func (s *imSessionStore) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.data))
	for k := range s.data {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// String 便于日志。
func (e imSessionEntry) String() string {
	return fmt.Sprintf("%s(%s)", e.Title, e.SessionID)
}
