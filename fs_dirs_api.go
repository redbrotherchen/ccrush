// 「添加授权目录」相关的接口：目录浏览器、可写性探测、新建目录，
// 以及「已授权目录」的列表与撤销。
//
// 与姊妹后端（claudecode-webui/backend）的差别只有一处数据来源：那边问飞牛的
// 统一网关（trim.file.getUserAccessibleFolders，要求 unix socket + TRIM_API_TOKEN
// + 用户 UID），而 ccrush 是被浏览器按端口直连的，拿不到可信的 X-Trim-Userid。
// 所以这里把**授权目录定义成「本应用登记过的工作区」**——也就是 crush 的
// workspace 列表。语义是一致的：这些目录就是 agent 能读写的范围，添加 =
// claim，撤销 = 取消登记，界面上的动作与文案完全对应。
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// claimClientID 是 claim 工作区用的固定 client_id。
//
// crush 会校验它是合法 UUID（短串会报 `invalid client_id: invalid UUID
// length`），所以不能写成 "ccrush" 这类可读名字。它只是调用方标识，不是
// workspace id——后者由 crush 分配且每次重启都会变。
const claimClientID = "a1b2c3d4-5566-4789-8abc-def012345678"

// dirsPayload 对应前端 useDirsStore 的 DirsPayload。
//
// Error 非空表示这次没查成，前端必须显示出来，不能当成「还没有授权目录」——
// 两者对用户意味着完全不同的动作。
type dirsPayload struct {
	Dirs      []string `json:"dirs"`
	Protected []string `json:"protected,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// protectedDirs 返回「撤销即自断手脚」的目录：二进制所在目录、安装根与数据目录。
// 撤销它们等于让运行中的进程读不到自己的二进制。
func (a *app) protectedDirs() []string {
	out := make([]string, 0, 4)
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			real = p
		}
		real = filepath.Clean(real)
		for _, have := range out {
			if have == real {
				return
			}
		}
		out = append(out, real)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		add(dir)
		// bin/ 的上一级就是安装根：整个根被撤销，二进制同样读不到。
		add(filepath.Dir(dir))
	}
	add(a.data)
	return out
}

// isAncestorDir 报告 parent 是否为 child 的严格祖先目录。
// 根目录单独处理：`/` 是任何绝对路径的祖先。
func isAncestorDir(parent, child string) bool {
	if parent == child {
		return false
	}
	if parent == string(filepath.Separator) {
		return filepath.IsAbs(child)
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// protectedConflict 判断撤销 path 会不会碰到应用自己的目录：
// path 就是受保护目录、是它的祖先、或落在它里面，都算冲突。
func (a *app) protectedConflict(path string) (string, bool) {
	path = filepath.Clean(path)
	for _, p := range a.protectedDirs() {
		guard := filepath.Clean(p)
		if guard == "" {
			continue
		}
		if path == guard || isAncestorDir(path, guard) || isAncestorDir(guard, path) {
			return guard, true
		}
	}
	return "", false
}

// handleDirs 处理「授权目录」列表：GET 列出，POST 添加一个目录。
//
// POST 必须在这里接上：前端「添加授权目录」提交的就是 `POST /api/dirs {path}`，
// 而本函数原先只实现了列表读取，POST 会落进同一个只读分支——接口返回 200、
// 目录却没加进去，界面于是表现为「添加失败」。
//
// 添加语义与 `/api/workspaces` 的 POST 完全一致（ccrush 拿不到飞牛的用户
// 授权接口，能授权的目录就是它登记过的工作区），所以直接复用那一份，
// 免得两处对「目录必须存在」等校验各写一遍再走偏。
func (a *app) handleDirs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		a.handleWorkspaceAdd(w, r)
		return
	}
	writeJSON(w, a.dirsSnapshot(r.Context()))
}

// dirsSnapshot 组装「授权目录」响应。抽出来是因为撤销接口也要回同一份清单，
// 而它**不能**回头再调 handleDirs/1—那个函数按 method 分流：撤销是 POST，
// 再进去就会被当成「添加」，此时请求体早被读完，只会解码出 EOF 并回 400。
// 于是撤销明明成功了，前端却看到「请求体解析失败：EOF」。
func (a *app) dirsSnapshot(ctx context.Context) dirsPayload {
	p, err := a.workspacePayload(ctx)
	if err != nil {
		return dirsPayload{
			Dirs:      []string{},
			Protected: a.protectedDirs(),
			Error:     "读取授权目录失败：" + err.Error(),
		}
	}
	out := dirsPayload{Dirs: []string{}, Protected: a.protectedDirs()}
	items, _ := p["workspaces"].([]map[string]any)
	for _, it := range items {
		if s, ok := it["path"].(string); ok && s != "" {
			out.Dirs = append(out.Dirs, s)
		}
	}
	sort.Strings(out.Dirs)
	return out
}

// handleDirsRemove 撤销一个目录的授权（= 取消登记该工作区）。
//
// 撤销后 agent 立刻失去该目录，所以是破坏性动作；目录本身与
// <path>/.crush/crush.db 里的会话记录都不动，重新添加即可恢复。
func (a *app) handleDirsRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, "请求体解析失败："+err.Error(), http.StatusBadRequest)
		return
	}
	path := filepath.Clean(strings.TrimSpace(req.Path))
	if !filepath.IsAbs(path) {
		writeErr(w, "path 必须是绝对路径", http.StatusBadRequest)
		return
	}
	if guard, blocked := a.protectedConflict(path); blocked {
		writeErr(w, "这是应用自己的目录（"+guard+"），不能撤销授权", http.StatusBadRequest)
		return
	}
	list, err := a.crush.ListWorkspaces(r.Context())
	if err != nil {
		writeErr(w, "读取授权目录失败："+err.Error(), http.StatusBadGateway)
		return
	}
	target := ""
	for _, ws := range list {
		if filepath.Clean(ws.Path) == path {
			target = ws.ID
			break
		}
	}
	if target != "" {
		if err := a.crush.RemoveWorkspace(r.Context(), target, claimClientID); err != nil {
			writeErr(w, "撤销授权失败："+err.Error(), http.StatusBadGateway)
			return
		}
	}
	// 授权清单里必须同步删掉：否则下次 crush 重启又会把它 claim 回来，
	// 用户看到的「撤销」形同虚设。
	a.forgetAuthorizedDir(path)
	// 视图层也要忘记它：否则 hidden 列表之外的显示名/当前选择会指向已撤销目录。
	a.mu.Lock()
	if a.state.WorkspacePath == path {
		a.state.WorkspacePath = ""
	}
	a.wsAt = time.Time{}
	a.mu.Unlock()
	a.saveState()

	writeJSON(w, a.dirsSnapshot(r.Context()))
}

// fsPickEntry 是目录选择器里的一行：只回名字与绝对路径。
type fsPickEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// fsPickPayload 对应前端 FsPickListing。
//
// Error 不能省：列表为空有两种完全不同的原因——目录真的空了，或者读不了
// （fnOS 的 /vol2 与 /vol2/1000 是「可穿越不可列」的 711，能进去却列不出
// 内容）。只回一个空数组，界面就说「这个目录下没有子目录」，用户会以为
// 目录确实是空的，然后反复去翻盘。把原因带回去，前端才能说实话。
type fsPickPayload struct {
	Path    string        `json:"path"`
	Parent  string        `json:"parent"`
	Entries []fsPickEntry `json:"entries"`
	Roots   []string      `json:"roots"`
	Error   string        `json:"error,omitempty"`
}

// browseRoots 返回选择器的快捷入口：共享目录 + 常见挂载点 + home。
func (a *app) browseRoots() []string {
	seen := make(map[string]bool)
	out := make([]string, 0, 8)
	add := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "." || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range strings.Split(os.Getenv("TRIM_DATA_SHARE_PATHS"), ":") {
		if p != "" {
			add(filepath.Dir(p))
		}
	}
	// fnOS 的卷挂在 /vol1..N，列出来用户才好直接进。
	if ents, err := os.ReadDir("/"); err == nil {
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() && len(name) > 3 && strings.HasPrefix(name, "vol") {
				add("/" + name)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	add("/")
	sort.Strings(out)
	return out
}

// browseDirs 列出一个目录下的子目录。path 为空时从第一个 root 开始。
//
// 只回目录：这是「选一个目录去授权」的选择器，列文件没有意义。
func (a *app) browseDirs(path string, hidden bool) (fsPickPayload, error) {
	roots := a.browseRoots()
	p := strings.TrimSpace(path)
	if p == "" {
		p = roots[0]
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return fsPickPayload{}, os.ErrInvalid
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		// 带上原因：见 fsPickPayload.Error 的注释。
		return fsPickPayload{
			Path:    p,
			Parent:  filepath.Dir(p),
			Entries: []fsPickEntry{},
			Roots:   roots,
			Error:   "无法读取这个目录：" + err.Error(),
		}, err
	}
	out := make([]fsPickEntry, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		if !hidden && strings.HasPrefix(name, ".") {
			continue
		}
		// 目录与「指向目录的软链」都要能进去：fnOS 的共享目录本身就是软链。
		full := filepath.Join(p, name)
		if !e.IsDir() {
			if st, err := os.Stat(full); err != nil || !st.IsDir() {
				continue
			}
		}
		out = append(out, fsPickEntry{Name: name, Path: full})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return fsPickPayload{Path: p, Parent: filepath.Dir(p), Entries: out, Roots: roots}, nil
}

// handleFsList 是「添加授权目录」弹窗的目录浏览器。
//
// 这是敏感接口（能枚举宿主机目录），所以同样挂在鉴权后面；路径不限在某个根
// 之内——否则「授权任意目录」就无从操作。浏览本身只读。
func (a *app) handleFsList(w http.ResponseWriter, r *http.Request) {
	hidden := false
	if v := r.URL.Query().Get("hidden"); v != "" {
		hidden = v == "1" || strings.EqualFold(v, "true")
	}
	p, err := a.browseDirs(r.URL.Query().Get("path"), hidden)
	if err != nil {
		// 目录不存在/无权限时仍回 200 与当前路径，前端据此提示而不是清空界面。
		writeJSON(w, p)
		return
	}
	writeJSON(w, p)
}

// handleFsMkdir 在指定目录下新建一层子目录（弹窗里的「新建文件夹」）。
func (a *app) handleFsMkdir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, "请求体解析失败："+err.Error(), http.StatusBadRequest)
		return
	}
	parent := filepath.Clean(strings.TrimSpace(req.Path))
	name := strings.TrimSpace(req.Name)
	if !filepath.IsAbs(parent) {
		writeErr(w, "path 必须是绝对路径", http.StatusBadRequest)
		return
	}
	// 只允许单层名字：带分隔符就能在别处建目录。
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		writeErr(w, "文件夹名不能为空，也不能包含斜杠", http.StatusBadRequest)
		return
	}
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o775); err != nil {
		writeErr(w, "新建文件夹失败："+err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"path": dir})
}

// checkWritable 探测应用用户能否真的在 dir 里落一个文件。
//
// 只看 os.Stat 的权限位不够：fnOS 用 ACL，权限位可能是 0 但实际可写，
// 也可能反之。真写一个临时文件最准，写完立刻删掉。
func checkWritable(dir string) error {
	dir = filepath.Clean(dir)
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return &os.PathError{Op: "stat", Path: dir, Err: os.ErrInvalid}
	}
	f, err := os.CreateTemp(dir, ".ccrush-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return nil
}

// handleFsAccess 报告应用用户能否直接在目标目录里读写。
//
// 「添加授权目录」用它决定要不要提示去飞牛授权：应用自己的数据目录、用户已经
// 授权过的共享本来就能写，再弹一次确认是纯噪音。探测失败也回 200（writable=false），
// 由界面提示，而不是让整个弹窗报错。
func (a *app) handleFsAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, "请求体解析失败："+err.Error(), http.StatusBadRequest)
		return
	}
	abs := filepath.Clean(strings.TrimSpace(req.Path))
	if err := checkWritable(abs); err != nil {
		writeJSON(w, map[string]any{"path": abs, "writable": false, "reason": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"path": abs, "writable": true})
}
