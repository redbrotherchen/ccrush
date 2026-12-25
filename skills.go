package main

// 技能中心：读写 crush 自己的技能加载路径。
//
// crush 遵循 Agent Skills 开放标准（crush.charm.land/integrations/skills）：
// 一个技能 = 一个目录 + SKILL.md，YAML frontmatter 里有 name/description。
// 发现路径分两级：
//
//	全局（对应本后端的 personal）
//	  ~/.config/agents/skills   ~/.config/crush/skills
//	  ~/.agents/skills          ~/.claude/skills
//	项目（对应 project，相对当前工作区）
//	  .agents/skills  .crush/skills  .claude/skills  .cursor/skills
//
// 这里不做「把 claude 的技能搬过来」——只按 crush 会扫的路径原样列出，
// 新建/覆盖统一落到 crush 的主目录（~/.config/crush/skills 或 <ws>/.crush/skills），
// 已存在于其它目录的同名技能则原地读写，不复制不搬家。
//
// 前端期望的契约照搬 ccweb（同一套 React 面板），字段名不能改。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"ccrush/internal/crushapi"
)

type skillEntry struct {
	Name        string    `json:"name"`
	Scope       string    `json:"scope"`
	Description string    `json:"description"`
	Path        string    `json:"path"`
	Updated     time.Time `json:"updated"`
	Size        int64     `json:"size"`
	ReadOnly    bool      `json:"read_only"`
	Invalid     string    `json:"invalid,omitempty"`
}

type skillDoc struct {
	skillEntry
	Content string `json:"content"`
}

// maxSkillContent 与 ccweb 一致：技能是提示词，正常几 KB。
const maxSkillContent = 1 << 20

var skillNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// skillPersonalRoots 返回全局技能目录，第一项是新建/覆盖时的落点。
func skillPersonalRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{
		filepath.Join(home, ".config", "crush", "skills"),
		filepath.Join(home, ".config", "agents", "skills"),
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".claude", "skills"),
	}
}

// skillProjectRoots 返回项目技能目录，第一项是新落地。
func skillProjectRoots(ws string) []string {
	if ws == "" {
		return nil
	}
	return []string{
		filepath.Join(ws, ".crush", "skills"),
		filepath.Join(ws, ".agents", "skills"),
		filepath.Join(ws, ".claude", "skills"),
		filepath.Join(ws, ".cursor", "skills"),
	}
}

// skillRoots 按 scope 解析扫描顺序（writeRoot 为首项）。synced 在 crush 里没有对应物。
func (a *app) skillRoots(scope, ws string) (dirs []string, writeRoot string, err error) {
	switch scope {
	case "personal", "":
		dirs = skillPersonalRoots()
	case "project":
		if ws == "" {
			return nil, "", errors.New("当前没有工作区，无法读取项目技能")
		}
		dirs = skillProjectRoots(ws)
	case "synced":
		return nil, "", errors.New("该来源只读")
	default:
		return nil, "", errors.New("未知的技能来源")
	}
	if len(dirs) == 0 {
		return nil, "", errors.New("无法定位技能目录")
	}
	return dirs, dirs[0], nil
}

// scanSkillDir 读一个技能目录的元信息；不是技能则 ok=false。
func scanSkillDir(dir, name, scope string) (skillEntry, bool) {
	md := filepath.Join(dir, "SKILL.md")
	st, err := os.Stat(md)
	if err != nil || st.IsDir() {
		return skillEntry{}, false
	}
	e := skillEntry{
		Name:     name,
		Scope:    scope,
		Path:     md,
		Updated:  st.ModTime(),
		Size:     st.Size(),
		ReadOnly: false,
	}
	data, err := os.ReadFile(md)
	if err != nil {
		e.Invalid = err.Error()
		return e, true
	}
	fm, _ := parseSkillFrontmatter(string(data))
	if n := strings.TrimSpace(fm["name"]); n != "" {
		e.Name = n
	}
	e.Description = strings.TrimSpace(fm["description"])
	return e, true
}

// parseSkillFrontmatter 取 YAML frontmatter 的 key/value（只认单行与块标量）。
// 不引 yaml 依赖：技能头只有 name/description 这类平铺字段。
func parseSkillFrontmatter(content string) (map[string]string, string) {
	out := map[string]string{}
	text := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(text, "---") {
		return out, text
	}
	rest := strings.TrimPrefix(text, "---")
	rest = strings.TrimPrefix(rest, "\n")
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return out, text
	}
	head := rest[:end]
	body := rest[end+4:]
	body = strings.TrimPrefix(body, "\n")

	var lastKey string
	var block []string
	flush := func() {
		if lastKey != "" && len(block) > 0 {
			out[lastKey] = strings.TrimSpace(strings.Join(block, " "))
			block = nil
		}
	}
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if indent := len(line) - len(strings.TrimLeft(line, " \t")); indent > 0 && lastKey != "" {
			block = append(block, strings.TrimSpace(line))
			continue
		}
		flush()
		idx := strings.Index(line, ":")
		if idx <= 0 {
			lastKey = ""
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		// 块标量（| 或 >）留给后续缩进行填充
		if val == "|" || val == ">" || val == "|-" || val == ">-" {
			lastKey, block = key, nil
			continue
		}
		lastKey = ""
		out[key] = unquoteYAML(val)
	}
	flush()
	return out, body
}

func unquoteYAML(v string) string {
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// listSkillsIn 扫一组目录下的全部技能；同名只留第一个（主目录优先）。
func listSkillsIn(dirs []string, scope string) []skillEntry {
	out := []skillEntry{}
	seen := map[string]bool{}
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, de := range entries {
			if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
				names = append(names, de.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if seen[name] {
				continue
			}
			if e, ok := scanSkillDir(filepath.Join(root, name), name, scope); ok {
				seen[name] = true
				out = append(out, e)
			}
		}
	}
	return out
}

// locateSkill 找某技能真实所在目录；不存在则返回新建落点。
func locateSkill(dirs []string, writeRoot, name string) (dir string, exists bool) {
	for _, root := range dirs {
		p := filepath.Join(root, name, "SKILL.md")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return filepath.Join(root, name), true
		}
	}
	return filepath.Join(writeRoot, name), false
}

// slashCommandEntries 把磁盘技能和上游自定义命令折成前端 `/` 菜单能用的
// CommandInfo 列表（见 hub.go 的 session.snapshot）。
//
// 前端 `visibleCommands(init.commands, ...)` 在会话有 initialize 回包时**只信
// init.commands**，不再读 /api/skills。后端必须把技能填进去，否则 `/` 菜单只剩
// PINNED_COMMANDS 的 compact。
//
// 不带 builtin 字段：前端按「缺 builtin」判为技能，分段显示在「技能」一栏。
// 自定义命令的 id 形如 `user:review` / `project:git:fix`，一并列出供点选；
// 选中后前端会把 `/user:review ` 填进输入框，再由用户补全参数/正文。
func slashCommandEntries(wsPath, wsID string, api *crushapi.Client, ctx context.Context) []map[string]any {
	personal := listSkillsIn(skillPersonalRoots(), "personal")
	project := listSkillsIn(skillProjectRoots(wsPath), "project")
	seen := map[string]bool{}
	out := []map[string]any{}
	for _, entries := range [][]skillEntry{personal, project} {
		for _, e := range entries {
			if e.Invalid != "" || seen[e.Name] {
				continue
			}
			seen[e.Name] = true
			item := map[string]any{"name": e.Name}
			if e.Description != "" {
				item["description"] = e.Description
			}
			out = append(out, item)
		}
	}
	if api != nil && wsID != "" {
		if cmds, err := api.ListCustomCommands(ctx, wsID); err == nil {
			for _, c := range cmds {
				if c.ID == "" || seen[c.ID] {
					continue
				}
				seen[c.ID] = true
				item := map[string]any{"name": c.ID}
				if len(c.Arguments) > 0 {
					parts := make([]string, 0, len(c.Arguments))
					for _, arg := range c.Arguments {
						parts = append(parts, "$"+arg.ID)
					}
					item["argumentHint"] = strings.Join(parts, " ")
				}
				out = append(out, item)
			}
		}
	}
	return out
}

// currentWorkspacePath 取当前工作区路径（project scope 用）。
func (a *app) currentWorkspacePath(r *http.Request) string {
	_, p, err := a.workspace(r.Context())
	if err != nil || p == "" {
		return ""
	}
	return p
}

// resolveSkillCwd 决定项目技能挂在哪个工作区。
//
// 前端允许「把技能建到另一个仓库」，所以优先用请求里的 cwd；但它必须出现在
// crush 的 workspace 列表里，否则就是往任意路径写文件——直接拒绝。
func (a *app) resolveSkillCwd(r *http.Request, cwd string) (string, error) {
	list, err := a.crush.ListWorkspaces(r.Context())
	if err != nil {
		// 列表拿不到时退回当前工作区；当前也没有才报错。
		if ws := a.currentWorkspacePath(r); ws != "" {
			return ws, nil
		}
		return "", err
	}
	if cwd == "" {
		if len(list) == 0 {
			return "", errors.New("crush 里还没有工作区：请先在项目目录里跑一次 crush TUI 挂载工作区")
		}
		return list[0].Path, nil
	}
	for _, w := range list {
		if filepath.Clean(w.Path) == filepath.Clean(cwd) {
			return w.Path, nil
		}
	}
	return "", errors.New("该工作区不在 crush 的列表里")
}

// ---- handlers ----

// handleCommands 转发上游 /v1/workspaces/{id}/commands（自定义命令的权威数据源）。
func (a *app) handleCommands(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, "仅支持 GET", http.StatusMethodNotAllowed)
		return
	}
	wsID, _, err := a.workspace(r.Context())
	if err != nil {
		writeErr(w, "读不到工作区："+err.Error(), http.StatusServiceUnavailable)
		return
	}
	cmds, err := a.crush.ListCustomCommands(r.Context(), wsID)
	if err != nil {
		writeErr(w, "读取自定义命令失败："+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"commands": cmds})
}

func (a *app) handleSkillsList(w http.ResponseWriter, r *http.Request) {
	personalDirs, personalRoot, err := a.skillRoots("personal", "")
	if err != nil {
		writeErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	personal := listSkillsIn(personalDirs, "personal")

	project := []skillEntry{}
	projectRoot := ""
	if ws, err := a.resolveSkillCwd(r, r.URL.Query().Get("cwd")); err == nil && ws != "" {
		if dirs, _, err := a.skillRoots("project", ws); err == nil {
			project = listSkillsIn(dirs, "project")
			projectRoot = ws
		}
	}

	writeJSON(w, map[string]any{
		"personal":      personal,
		"project":       project,
		"synced":        []skillEntry{}, // crush 没有 claude.ai 同步技能这类来源
		"project_root":  projectRoot,
		"personal_root": personalRoot,
	})
}

func (a *app) handleSkillDoc(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.skillRead(w, r)
	case http.MethodPut, http.MethodPost:
		// POST 是 PUT 的别名，同一份写入逻辑。
		// 存在理由：微信/App 内置的老 WebKit WebView 发不出 PATCH/PUT 的请求体
		// （请求头到了、body 丢失，服务端会一直阻塞在 Decode 上直到客户端超时），
		// 前端在 lib/runtime.ts 的 degradeUnsupportedMethod 里把这类写请求换成 POST。
		a.skillWrite(w, r)
	case http.MethodDelete:
		a.skillDelete(w, r)
	default:
		writeErr(w, "不支持的请求方法", http.StatusMethodNotAllowed)
	}
}

func (a *app) skillRead(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	name := r.URL.Query().Get("name")
	if !skillNameRe.MatchString(name) {
		writeErr(w, "非法技能名", http.StatusBadRequest)
		return
	}
	ws, wsErr := a.resolveSkillCwd(r, r.URL.Query().Get("cwd"))
	if wsErr != nil && scope == "project" {
		writeErr(w, wsErr.Error(), http.StatusBadRequest)
		return
	}
	dirs, writeRoot, err := a.skillRoots(scope, ws)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, exists := locateSkill(dirs, writeRoot, name)
	if !exists {
		writeErr(w, "技能不存在", http.StatusNotFound)
		return
	}
	md := filepath.Join(dir, "SKILL.md")
	data, err := os.ReadFile(md)
	if err != nil {
		writeErr(w, "读取 SKILL.md 失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	e, _ := scanSkillDir(dir, name, scope)
	writeJSON(w, skillDoc{skillEntry: e, Content: string(data)})
}

func (a *app) skillWrite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cwd     string `json:"cwd"`
		Scope   string `json:"scope"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSkillContent*4)).Decode(&body); err != nil {
		writeErr(w, "请求体解析失败", http.StatusBadRequest)
		return
	}
	if !skillNameRe.MatchString(body.Name) {
		writeErr(w, "非法技能名", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		writeErr(w, "SKILL.md 内容为空", http.StatusBadRequest)
		return
	}
	if len(body.Content) > maxSkillContent {
		writeErr(w, "SKILL.md 过大", http.StatusBadRequest)
		return
	}
	ws, wsErr := a.resolveSkillCwd(r, body.Cwd)
	if wsErr != nil && body.Scope == "project" {
		writeErr(w, wsErr.Error(), http.StatusBadRequest)
		return
	}
	dirs, writeRoot, err := a.skillRoots(body.Scope, ws)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, _ := locateSkill(dirs, writeRoot, body.Name)
	// 目录可能是符号链接：写入会落到受管目录之外，直接拒绝。
	if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		writeErr(w, "技能目录是符号链接，拒绝写入", http.StatusForbidden)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, "创建技能目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	md := filepath.Join(dir, "SKILL.md")
	tmp := md + ".tmp"
	if err := os.WriteFile(tmp, []byte(body.Content), 0o644); err != nil {
		writeErr(w, "写入失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmp, md); err != nil {
		_ = os.Remove(tmp)
		writeErr(w, "写入失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	e, _ := scanSkillDir(dir, body.Name, body.Scope)
	writeJSON(w, skillDoc{skillEntry: e, Content: body.Content})
}

func (a *app) skillDelete(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	name := r.URL.Query().Get("name")
	if !skillNameRe.MatchString(name) {
		writeErr(w, "非法技能名", http.StatusBadRequest)
		return
	}
	ws, wsErr := a.resolveSkillCwd(r, r.URL.Query().Get("cwd"))
	if wsErr != nil && scope == "project" {
		writeErr(w, wsErr.Error(), http.StatusBadRequest)
		return
	}
	dirs, writeRoot, err := a.skillRoots(scope, ws)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	dir, exists := locateSkill(dirs, writeRoot, name)
	if !exists {
		writeErr(w, "技能不存在", http.StatusNotFound)
		return
	}
	if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		writeErr(w, "技能目录是符号链接，拒绝删除", http.StatusForbidden)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		writeErr(w, "删除失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleSkillImport 从服务端路径批量导入（前端「从 NAS 导入」走这里）。
// 每个来源可以是含 SKILL.md 的目录，也可以是 SKILL.md 本身。
func (a *app) handleSkillImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cwd   string   `json:"cwd"`
		Scope string   `json:"scope"`
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, "请求体解析失败", http.StatusBadRequest)
		return
	}
	if len(body.Paths) > 50 {
		writeErr(w, "一次最多导入 50 个技能", http.StatusBadRequest)
		return
	}
	ws, wsErr := a.resolveSkillCwd(r, body.Cwd)
	if wsErr != nil && body.Scope == "project" {
		writeErr(w, wsErr.Error(), http.StatusBadRequest)
		return
	}
	dirs, writeRoot, err := a.skillRoots(body.Scope, ws)
	if err != nil {
		writeErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	type result struct {
		Path  string `json:"path,omitempty"`
		Name  string `json:"name,omitempty"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	results := make([]result, 0, len(body.Paths))
	saved := 0
	for _, p := range body.Paths {
		src := p
		if st, err := os.Stat(src); err != nil {
			results = append(results, result{Path: p, OK: false, Error: "路径不可读"})
			continue
		} else if st.IsDir() {
			src = filepath.Join(src, "SKILL.md")
		}
		data, err := os.ReadFile(src)
		if err != nil {
			results = append(results, result{Path: p, OK: false, Error: "不是技能（缺少 SKILL.md）"})
			continue
		}
		name := filepath.Base(filepath.Dir(src))
		if fm, _ := parseSkillFrontmatter(string(data)); strings.TrimSpace(fm["name"]) != "" {
			name = strings.TrimSpace(fm["name"])
		}
		if !skillNameRe.MatchString(name) {
			results = append(results, result{Path: p, Name: name, OK: false, Error: "非法技能名"})
			continue
		}
		dir, _ := locateSkill(dirs, writeRoot, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			results = append(results, result{Path: p, Name: name, OK: false, Error: err.Error()})
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), data, 0o644); err != nil {
			results = append(results, result{Path: p, Name: name, OK: false, Error: err.Error()})
			continue
		}
		saved++
		results = append(results, result{Path: p, Name: name, OK: true})
	}
	writeJSON(w, map[string]any{"results": results, "saved": saved})
}
