// IM 渠道凭据的独立存储（`.security.json`）。
//
// ## 为什么单独一个文件
//
// `crushrc` 是 crush 的工作区配置文件，**会被读进模型上下文**。任何密钥写在那里
// 都等于直接喂给模型，所以 IM 渠道的 token/secret 必须另存。同理也不放进
// `state.json`：那份文件是「界面偏好 + 认证摘要」混装，和凭据混在一起会让
// 「这个能不能给前端」的判定变得含糊。
//
// ## 为什么是 JSON 而不是 YAML
//
// 用户最初说 `.security.yml`，但本项目零外部依赖（go.mod 只有 gorilla/websocket），
// 引一个 YAML 库只为读一层 `channel: {k: v}` 不划算；手写 YAML 子集解析器又会在
// 缩进/引号/多行标量上长期留坑。用户确认改用 JSON，标准库直接解析。
//
// ## 形状
//
//	{
//	  "feishu":   {"appId": "...", "appSecret": "...", "encryptKey": "...", "verificationToken": "..."},
//	  "dingtalk": {"appKey": "...", "appSecret": "...", "robotCode": "..."},
//	  "wecom":    {"corpId": "...", "token": "...", "encodingAesKey": "..."},
//	  "qqbot":    {"appId": "...", "appSecret": "..."},
//	  "weixin":   {"token": "...", "baseUrl": "..."},
//	  "webhook":  {"secret": "...", "headerToken": "..."}
//	}
//
// 键名与 `im-proto/<渠道>` 的 `Config` 字段（驼峰）一一对应，两份实现共用一套名字。
//
// ## 安全约定
//
//   - 文件权限 0600（只有应用用户能读）；
//   - **返回给浏览器的值一律掩码**（尾四位），真值只在后端进程内使用；
//   - 保存时收到掩码值意味着「这一项没改」，保留原值而不是把 `****abcd` 存进去。
//     这条是幂等保存的关键：界面不回填真值，用户只改其中一个字段时其余字段
//     会带着掩码一起提交，不还原就把凭据写坏了。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// maskPlaceholder 是掩码值的固定前缀，用来区分「这是掩码」和「这真的是个以 * 开头的密钥」。
const maskPlaceholder = "****"

// securityFile 是 `.security.json` 的内存形态。
//
// 外层键是渠道名，内层是「字段名 → 值」。用 map 而不是为六个渠道各写一个 struct：
// 渠道字段将来还会长（每个平台都在加东西），而为「保存时只更新提交了的字段」
// 这种通用操作写六份重复代码不值得。
type securityFile map[string]map[string]string

// securityStore 保护 `.security.json` 的读写。
type securityStore struct {
	mu   sync.Mutex
	path string
	data securityFile
}

func newSecurityStore(dataDir string) *securityStore {
	s := &securityStore{path: filepath.Join(dataDir, ".security.json")}
	s.load()
	return s
}

func (s *securityStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = securityFile{}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, &s.data)
	if s.data == nil {
		s.data = securityFile{}
	}
}

// save 原子落盘：先写临时文件再 rename，中途崩溃不会留下半份凭据。
func (s *securityStore) save() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

// masked 返回掩码后的全量配置，用于回给浏览器。
//
// 每个已保存的键都出现在结果里，值一律掩码——前端据此知道「哪一项已经配过」。
func (s *securityStore) masked() securityFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := securityFile{}
	for ch, fields := range s.data {
		m := map[string]string{}
		for k, v := range fields {
			if strings.TrimSpace(v) == "" {
				continue
			}
			m[k] = maskKey(v)
		}
		if len(m) > 0 {
			out[ch] = m
		}
	}
	return out
}

// merge 保存一批提交上来的字段。
//
// 三条规则：
//  1. 值为空串 → 删除该项（用户主动清空）；
//  2. 值是掩码形态（`****` 开头且与现有值的掩码相同）→ 视为「没改」，保留原值；
//  3. 其余 → 覆盖。
//
// 第 2 条是幂等保存的核心：界面不回填真值，用户只改一个字段时，未改动的
// 字段会带着 `****abcd` 一起回来，不还原就会把真凭据覆盖成一串星号。
func (s *securityStore) merge(in securityFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = securityFile{}
	}
	for ch, fields := range in {
		ch = strings.TrimSpace(ch)
		if ch == "" {
			continue
		}
		cur := s.data[ch]
		for k, v := range fields {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			v = strings.TrimSpace(v)
			switch {
			case v == "":
				// 主动清空
				if cur != nil {
					delete(cur, k)
				}
			case isMasked(v):
				// 掩码值：只有与现有值匹配时才当作「没改」。
				// 不匹配（前端传了个别的星号串）就当脏数据丢掉，宁可丢也不要
				// 把一个假值当成真凭据存进去。
				if cur == nil || !strings.HasSuffix(maskKey(cur[k]), v[len(maskPlaceholder):]) {
					continue
				}
			default:
				if cur == nil {
					cur = map[string]string{}
					s.data[ch] = cur
				}
				cur[k] = v
			}
		}
		if len(cur) == 0 {
			delete(s.data, ch)
		}
	}
	return s.save()
}

// isMasked 判断一个值是不是掩码形态（只由 * 加至多四位尾字符组成）。
func isMasked(v string) bool {
	if !strings.HasPrefix(v, maskPlaceholder) {
		return false
	}
	rest := v[len(maskPlaceholder):]
	if len(rest) == 0 || len(rest) > 4 {
		return false
	}
	for _, r := range rest {
		if r == '*' {
			return false
		}
	}
	return true
}

// get 取一个渠道的某项真值（供后端内部使用，绝不出现在 HTTP 响应里）。
func (s *securityStore) get(channel, key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[channel][key]
}

// channel 返回一个渠道的全部真值（副本），供后端拼 Config 用。
func (s *securityStore) channel(channel string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.data[channel]
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// pathForLog 只给日志用：路径本身不是秘密，这里集中一处以免别处手拼。
func (s *securityStore) pathForLog() string { return s.path }

// describe 生成一句「哪些渠道配了哪几项」的摘要（不含值），便于排障。
func (s *securityStore) describe() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return "未配置任何渠道"
	}
	parts := make([]string, 0, len(s.data))
	for ch, fields := range s.data {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		parts = append(parts, fmt.Sprintf("%s(%d)", ch, len(keys)))
	}
	return strings.Join(parts, " ")
}

// ---- HTTP ----

// handleSecurity 是 /api/security：GET 返回掩码后的渠道配置，PUT/POST 保存。
//
// GET 的响应里**没有任何真值**（见 masked），前端据此知道哪项已配置。
func (a *app) handleSecurity(w http.ResponseWriter, r *http.Request) {
	if a.security == nil {
		writeErr(w, "安全存储未初始化", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]any{
			"channels": a.security.masked(),
			"path":     a.security.pathForLog(),
		})
	case http.MethodPut, http.MethodPost:
		var body securityFile
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, "请求体不是合法的 JSON", http.StatusBadRequest)
			return
		}
		if err := a.security.merge(body); err != nil {
			writeErr(w, "保存失败："+err.Error(), http.StatusInternalServerError)
			return
		}
		// 凭据变了，IM 渠道必须按新值重建——渠道对象是启动时用凭据构造的，
		// 不重建的话用户在界面上刚填的 appId 永远不会生效（表现为「配了没用」）。
		//
		// 这里只重建、不改运行状态：正在跑的桥保持运行，新渠道下一轮就能收到消息。
		if a.im != nil {
			a.im.Reload()
			// 原本没跑、现在有凭据了，顺手起来——不然用户还得再点一次「启动」。
			if !a.im.Running() {
				a.im.Start()
			}
		}
		writeJSON(w, map[string]any{
			"ok":       true,
			"channels": a.security.masked(),
		})
	default:
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
