package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"ccrush/internal/crushapi"
)

// 大模型（provider）设置的读写与探测。
//
// 与「设置 → 通用」那类纯配置项不同，这里动的是 crush 的 **provider 表**：
// 一个 provider 就是一条「Base URL + API Key + 模型清单」，写到全局配置
// （ScopeGlobal）——用户期望「改一次所有工作区都生效」，而项目内
// .crush/crush.json 只有那一个目录看得到。
//
// 前端契约与 ccweb 的「设置 → 模型」页一致（provider 数组整体替换语义），
// 所以这里刻意沿用同一套字段名（base_url / api_key_set / model_meta …），
// 差别只在协议这一项：crush 支持 messages / completions / responses 三种
// 线上协议，而 ccweb 恒为 Anthropic Messages。crush 的后端不认这一项就会
// 404，所以它必须由用户可见、可改。

const (
	// redactedValue 是上游 crush v1.2.0 起在 GET /config 中替换所有密钥的哨兵值
	// (internal/oauth/token.go: RedactedValue)。回读判断不能把它当真实密钥。
	redactedValue = "[redacted]"
	// llmProbeTimeout 是拉模型目录 / 验证单模型的整体上限。
	llmProbeTimeout = 15 * time.Second
	// llmReadLimit 是响应读取上限。模型目录可能很大（单模型带 description
	// 就几百字节），上限给小了会把 JSON 截断后误报「不是合法 JSON」。
	llmReadLimit = 4 << 20
)

// providerIDPattern 限制 provider id 的字符集：它会被拼进配置的
// JSONPath（providers.<id>.base_url），带点号或空格的 id 会让 sjson
// 解析成错误的路径层级。
var providerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// llmAPITypes 是 crush 认的线上协议。litellm / ollama 这些本质是
// OpenAI 兼容，归到 completions 就够，不必在界面上摊开。
var llmAPITypes = []string{"messages", "completions", "responses"}

func normalizeAPIType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	for _, known := range llmAPITypes {
		if t == known {
			return t
		}
	}
	return ""
}

// llmModelSpec 是模型的展示与能力元数据（与前端 ModelSpec 对齐）。
//
// 与 crush 的 Model 结构是双向映射：context_window / default_max_tokens 直接
// 对应；reasoning_efforts 对应 reasoning.effort_levels[].value；supports_image
// 对应 capabilities.vision。
type llmModelSpec struct {
	Name             string   `json:"name,omitempty"`
	ContextWindow    int64    `json:"context_window,omitempty"`
	MaxOutputTokens  int64    `json:"max_output_tokens,omitempty"`
	ReasoningEfforts []string `json:"reasoning_efforts"`
	SupportsImage    bool     `json:"supports_image"`
}

// llmProvider 是一个提供商的脱敏视图。密钥永不回传，只给「有没有」与尾四位。
type llmProvider struct {
	ID         string                  `json:"id"`
	Name       string                  `json:"name"`
	BaseURL    string                  `json:"base_url"`
	APIType    string                  `json:"api_type"`
	APIKeySet  bool                    `json:"api_key_set"`
	APIKeyMask string                  `json:"api_key_masked"`
	Auth       string                  `json:"auth"`
	ModelsPath string                  `json:"models_path"`
	Models     []string                `json:"models"`
	ModelMeta  map[string]llmModelSpec `json:"model_meta"`
	Subagent   string                  `json:"subagent_model"`
}

// ---- 读 ----

// rawProviders 返回 provider 表（以 id 为键的原始 map）。
func rawProviders(cfg map[string]any) map[string]any {
	raw, _ := cfg["providers"].(map[string]any)
	return raw
}

// parseLLMProviders 从配置里取出全部 provider，按 id 排序保证顺序稳定
// （map 遍历是随机的）。
func parseLLMProviders(cfg map[string]any) []llmProvider {
	raw := rawProviders(cfg)
	if len(raw) == 0 {
		return nil
	}
	ids := make([]string, 0, len(raw))
	for id := range raw {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]llmProvider, 0, len(ids))
	for _, id := range ids {
		m, _ := raw[id].(map[string]any)
		if len(m) == 0 {
			continue
		}
		key := asString(m["api_key"])
		if key == redactedValue {
			key = ""
		}
		auth := "x-api-key"
		if strings.HasPrefix(key, "Bearer ") {
			// crush 对 Anthropic 协议的这一条是有意义的：带前缀时它把整串
			// 塞进 Authorization，否则走 x-api-key。
			auth = "bearer"
			key = strings.TrimSpace(strings.TrimPrefix(key, "Bearer "))
		}
		p := llmProvider{
			ID:        id,
			Name:      asString(m["name"]),
			BaseURL:   asString(m["base_url"]),
			APIType:   asString(m["type"]),
			APIKeySet: key != "",
			Auth:      auth,
			ModelMeta: map[string]llmModelSpec{},
		}
		if p.Name == "" {
			p.Name = id
		}
		if p.APIType == "" {
			// crush 在 type 缺省时按 completions 走（见 load.go 的
			// NormalizeProviderType）。这里报出它真正的取值，界面才不用猜。
			p.APIType = "completions"
		}
		if p.Auth != "bearer" && p.APIType != "messages" {
			// OpenAI 兼容协议恒走 Authorization: Bearer，密钥本身不带前缀，
			// 所以前缀只能判出 Anthropic 那一侧，另一侧要按协议补。
			p.Auth = "bearer"
		}
		if key != "" {
			p.APIKeyMask = maskKey(key)
		}
		// 同一个模型可能在配置里出现两次：crushrc 里的 `model add` 与全局
		// JSON 里 models 数组会合并成一份（crushrc 每次 server 启动都重放）。
		// 不去重的话界面上会有两条一模一样的模型。
		seenModel := map[string]bool{}
		if models, ok := m["models"].([]any); ok {
			for _, item := range models {
				mm, _ := item.(map[string]any)
				modelID := asString(mm["id"])
				if modelID == "" || seenModel[modelID] {
					continue
				}
				seenModel[modelID] = true
				p.Models = append(p.Models, modelID)
				p.ModelMeta[modelID] = modelSpecFromConfig(mm)
			}
		}
		out = append(out, p)
	}
	return out
}

// modelsView 是设置页要的全部模型信息：provider 表 + 当前选中项。
type modelsView struct {
	providers        []llmProvider
	selectedProvider string
	selectedModel    string
}

// readModelsView 读一次真实配置。读不到返回 nil，由调用方给出空壳
// （前端据此显示「还没添加模型」，不阻塞聊天）。
//
// 「有时读不出」的两个真实原因都在这儿处理：
//   - crush server 正在起/正在重载工作区时，ListWorkspaces 会短暂返回空表或
//     连接被拒（它 reload 时会关掉监听）。重试一次就能过去，不必让用户看到
//     一整张空 provider 表。
//   - 配置读成功但 provider 表为空（冷启动还没挂载全局配置）同样值得再读一次。
//
// 都失败时回落到上一次读成功的那份（modelsCache）：设置页是**读写同一份表**的
// 界面，空白表会让用户以为配置丢了，然后照着空表保存一次，真的把 provider 删掉。
func (a *app) readModelsView(ctx context.Context) *modelsView {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return a.cachedModelsView()
			case <-time.After(250 * time.Millisecond):
			}
		}
		wsID, _, err := a.workspace(ctx)
		if err != nil {
			lastErr = err
			// 工作区表空了多半是 crush 重启后没重新 claim：只针对 preferred
			// 路径单点补认领一次（幂等），不刷整表 re-claim。
			if p := strings.TrimSpace(a.preferPath); p != "" {
				if _, cerr := a.crush.CreateWorkspace(ctx, filepath.Clean(p), claimClientID); cerr == nil {
					continue
				}
			}
			break
		}
		cfg, err := a.crush.GetWorkspaceRawConfig(ctx, wsID)
		if err != nil {
			lastErr = err
			continue
		}
		prov, model := a.selectedModel(ctx)
		if prov == "" && model == "" {
			a.mu.Lock()
			prov, model = a.state.SelectedProv, a.state.SelectedModel
			a.mu.Unlock()
		}
		view := &modelsView{
			providers:        parseLLMProviders(cfg),
			selectedProvider: prov,
			selectedModel:    model,
		}
		a.mu.Lock()
		a.modelsCache = view
		a.mu.Unlock()
		return view
	}
	if lastErr != nil {
		log.Printf("读取模型配置失败（用上一次的结果兜底）：%v", lastErr)
	}
	return a.cachedModelsView()
}

// cachedModelsView 返回上一次读成功的模型视图（拷贝一份，免得调用方改到缓存）。
func (a *app) cachedModelsView() *modelsView {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.modelsCache == nil {
		return nil
	}
	cp := *a.modelsCache
	cp.providers = append([]llmProvider(nil), a.modelsCache.providers...)
	return &cp
}

// modelSpecFromConfig 把 crush 的 Model 结构折成前端那一份。
func modelSpecFromConfig(m map[string]any) llmModelSpec {
	spec := llmModelSpec{
		Name:            asString(m["name"]),
		ContextWindow:   asInt64(m["context_window"]),
		MaxOutputTokens: asInt64(m["default_max_tokens"]),
	}
	if reasoning, ok := m["reasoning"].(map[string]any); ok {
		if levels, ok := reasoning["effort_levels"].([]any); ok {
			for _, item := range levels {
				lm, _ := item.(map[string]any)
				if v := asString(lm["value"]); v != "" {
					spec.ReasoningEfforts = append(spec.ReasoningEfforts, v)
				}
			}
		}
	}
	if caps, ok := m["capabilities"].(map[string]any); ok {
		if v, ok := caps["vision"].(bool); ok {
			spec.SupportsImage = v
		}
	}
	return spec
}

// modelConfigFromSpec 是反向映射，产出可以直接写进 providers.<id>.models
// 的元素。crush 的 Model 有一批必填字段（pricing / reasoning / capabilities），
// 缺任何一项加载时会报 schema 错误，所以这里全部补齐。
//
// pricing 取已有配置里的那一份：用户没改价，不该因为保存模型列表就把它清零。
func modelConfigFromSpec(id string, spec llmModelSpec, existing map[string]any) map[string]any {
	out := map[string]any{
		"id":                 id,
		"name":               firstNonEmpty(spec.Name, id),
		"context_window":     defaultInt64(spec.ContextWindow, 128000),
		"default_max_tokens": defaultInt64(spec.MaxOutputTokens, 8192),
		"capabilities":       map[string]any{"vision": spec.SupportsImage, "audio": false},
	}
	if pricing, ok := existing["pricing"]; ok {
		out["pricing"] = pricing
	} else {
		out["pricing"] = map[string]any{"input": 0, "output": 0}
	}
	reasoning := map[string]any{"thinking": "toggleable"}
	if len(spec.ReasoningEfforts) == 0 {
		// 没有声明推理档位就等于「不推理」：写成 toggleable 会让界面上
		// 冒出一组切了也没用的档位。但**已存的开关键要沿用**——用户只是
		// 保存了一次模型列表，不该顺手把原本能思考的模型改成不能思考。
		thinking := "never"
		if prev, ok := existing["reasoning"].(map[string]any); ok {
			if v := asString(prev["thinking"]); v != "" {
				thinking = v
			}
		}
		reasoning["thinking"] = thinking
	} else {
		levels := make([]any, 0, len(spec.ReasoningEfforts))
		for _, v := range spec.ReasoningEfforts {
			levels = append(levels, map[string]any{"value": v, "display": effortDisplay(v)})
		}
		reasoning["effort_levels"] = levels
	}
	out["reasoning"] = reasoning
	return out
}

// effortDisplay 是档位的显示名，与 crush 自己的写法一致（首字母大写，
// xhigh 这类合写拆成两个词）。
func effortDisplay(v string) string {
	if v == "" {
		return ""
	}
	if v == "xhigh" {
		return "Extra high"
	}
	return strings.ToUpper(v[:1]) + v[1:]
}

// ---- 写 ----

// agentMissingHint 是 crush 在「工作区还没有 agent」时返回的那句话。
//
// 它区分了两种完全不同的失败：配置没写进去，和配置写进去了但没有 agent
// 可以重载。前者要用户改输入，后者后端自己 init 一次就能继续。
const agentMissingHint = "agent configuration is missing"

// ensureAgentApplied 让 crush 重新加载 agent 配置，必要时先 init。
//
// 全新认领的工作区（刚装完、还没发过第一句话）是没有 agent 的，此时
// `POST /agent/update` 会 500 `agent configuration is missing`。用户看到的
// 是「保存配置失败」，可实际上配置已经落盘了——只是没有一个 agent 去拾起它。
// 所以这里先试 update，撞到那句提示就 init 再 update 一次。
//
// 参数 label 只用于报错文案（「重载模型」/「重载配置」）。
func (a *app) ensureAgentApplied(ctx context.Context, wsID, label string) error {
	err := a.crush.UpdateAgent(ctx, wsID)
	if err == nil {
		return nil
	}
	if !strings.Contains(err.Error(), agentMissingHint) {
		return fmt.Errorf("%s失败：%w", label, err)
	}
	// init 本身失败才真的没救：把 init 的错报出去，别拿 update 的旧错盖住。
	if ierr := a.crush.InitAgent(ctx, wsID); ierr != nil {
		return fmt.Errorf("%s失败（初始化 agent 出错）：%w", label, ierr)
	}
	if err := a.crush.UpdateAgent(ctx, wsID); err != nil {
		return fmt.Errorf("%s失败（agent 已初始化，但重载仍失败）：%w", label, err)
	}
	return nil
}

// providerPatch 是前端提交的单个提供商（原本的 name/base_url/密钥/模型清单）。
type providerPatch struct {
	ID        string                  `json:"id"`
	Name      string                  `json:"name"`
	BaseURL   string                  `json:"base_url"`
	APIType   string                  `json:"api_type"`
	APIKey    string                  `json:"api_key"`
	ClearKey  bool                    `json:"clear_key"`
	Auth      string                  `json:"auth"`
	Models    []string                `json:"models"`
	ModelMeta map[string]llmModelSpec `json:"model_meta"`
}

// redoApplyProviders 是 v1.2.0+ 的 provider 写入路径。
//
// 上游把 config/set 收紧成 5 个 TUI 偏好键白名单后，providers.<id>.* 全部
// 返回 403，只能直接改 crush 自己的全局配置文件（~/.local/share/crush/crush.json，
// 由 CRUSH_GLOBAL_DATA / XDG_DATA_HOME / HOME 决定）。该文件用 <path>.lock
// 做进程间互斥，写盘后向托管引擎发 SIGHUP 重载（与上游 config/set 的
// atomicWrite + autoReload 等价）。
func (a *app) redoApplyProviders(ctx context.Context, wsID string, patches []providerPatch) error {
	path, err := globalCrushConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败：%w", err)
	}
	unlock, err := crushapi.LockConfigFile(ctx, path)
	if err != nil {
		return fmt.Errorf("锁定配置文件失败：%w", err)
	}
	defer unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("读取配置失败：%w", err)
		}
		data = []byte("{}")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("配置文件不是合法 JSON：%w", err)
	}
	raw, _ := cfg["providers"].(map[string]any)
	if raw == nil {
		raw = map[string]any{}
		cfg["providers"] = raw
	}

	existingModels := map[string]map[string]map[string]any{}
	for id, entry := range raw {
		m, _ := entry.(map[string]any)
		byModel := map[string]map[string]any{}
		if models, ok := m["models"].([]any); ok {
			for _, item := range models {
				mm, _ := item.(map[string]any)
				if mid := asString(mm["id"]); mid != "" {
					if _, dup := byModel[mid]; !dup {
						byModel[mid] = mm
					}
				}
			}
		}
		existingModels[id] = byModel
	}

	seen := map[string]bool{}
	for _, p := range patches {
		id := strings.TrimSpace(p.ID)
		if !providerIDPattern.MatchString(id) {
			return fmt.Errorf("提供商 ID「%s」只能用字母、数字、下划线和中划线，且不能以符号开头", id)
		}
		if seen[id] {
			return fmt.Errorf("提供商 ID「%s」重复", id)
		}
		seen[id] = true
		if strings.TrimSpace(p.BaseURL) == "" {
			return fmt.Errorf("提供商「%s」缺少 Base URL", id)
		}
		if len(p.Models) == 0 {
			return fmt.Errorf("提供商「%s」还没有任何模型，至少添加一个", id)
		}

		apiType := normalizeAPIType(p.APIType)
		if apiType == "" {
			apiType = "completions"
		}
		models := make([]any, 0, len(p.Models))
		for _, mid := range p.Models {
			mid = strings.TrimSpace(mid)
			if mid == "" {
				continue
			}
			models = append(models, modelConfigFromSpec(mid, p.ModelMeta[mid], existingModels[id][mid]))
		}
		m, _ := raw[id].(map[string]any)
		if m == nil {
			m = map[string]any{"id": id}
		}
		m["id"] = id
		m["name"] = firstNonEmpty(strings.TrimSpace(p.Name), id)
		m["base_url"] = strings.TrimSpace(p.BaseURL)
		m["type"] = apiType
		m["discover_models"] = false
		m["models"] = models
		delete(m, "disable")

		key := strings.TrimSpace(p.APIKey)
		if key != "" {
			stored := key
			if apiType == "messages" && p.Auth == "bearer" {
				stored = "Bearer " + key
			}
			m["api_key"] = stored
			// v1.2.0 起「一个 provider 只能有 key 或 login 之一」。
			delete(m, "oauth")
			delete(m, "chatgpt_models")
			delete(m, "grok_models")
		} else if p.ClearKey {
			delete(m, "api_key")
		}
		raw[id] = m
	}

	for id := range raw {
		if !seen[id] {
			delete(raw, id)
		}
	}

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败：%w", err)
	}
	if err := crushapi.AtomicWriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("写入配置失败：%w", err)
	}
	// 锁释放后立刻让引擎重载；SIGHUP 会重读磁盘并重建 agent 的模型配置。
	// 重载是异步的，轮询 /agent 就绪再让上层切模型，避免紧接着的 config/model
	// 撞上「coder agent configuration is missing」。
	if err := a.engine.ReloadConfig(); err != nil {
		return fmt.Errorf("配置已保存，但重载失败（重启 crush server 后生效）：%w", err)
	}
	if err := a.waitAgentReady(ctx, wsID, 5*time.Second); err != nil {
		// SIGHUP 至少已把新配置同步到磁盘和服务端；未就绪时让用户重载引擎即可，
		// 不要把「保存成功」误报成「保存失败」。
		log.Printf("provider 配置已保存，但 agent 尚未就绪：%v", err)
	}
	return nil
}

// waitAgentReady 等 SIGHUP 重载把工作区的 agent 重新建好。
func (a *app) waitAgentReady(ctx context.Context, wsID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		info, err := a.crush.GetAgentInfo(ctx, wsID)
		if err == nil {
			if info.IsReady {
				return nil
			}
			lastErr = errors.New("agent 尚未就绪")
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func globalCrushConfigPath() (string, error) {
	if v := strings.TrimSpace(os.Getenv("CRUSH_GLOBAL_DATA")); v != "" {
		return filepath.Join(v, "crush.json"), nil
	}
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" {
		return filepath.Join(v, "crush", "crush.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("取不到 HOME：%w", err)
	}
	return filepath.Join(home, ".local", "share", "crush", "crush.json"), nil
}

func (a *app) applyProviders(ctx context.Context, wsID string, patches []providerPatch) error {
	if len(patches) == 0 {
		return fmt.Errorf("至少要保留一个提供商")
	}

	cfg, err := a.crush.GetWorkspaceRawConfig(ctx, wsID)
	if err != nil {
		return fmt.Errorf("读取当前配置失败：%w", err)
	}
	existing := rawProviders(cfg)
	existingModels := map[string]map[string]map[string]any{}

	seen := map[string]bool{}
	for _, p := range patches {
		id := strings.TrimSpace(p.ID)
		if !providerIDPattern.MatchString(id) {
			return fmt.Errorf("提供商 ID「%s」只能用字母、数字、下划线和中划线，且不能以符号开头", id)
		}
		if seen[id] {
			return fmt.Errorf("提供商 ID「%s」重复", id)
		}
		seen[id] = true
		if strings.TrimSpace(p.BaseURL) == "" {
			return fmt.Errorf("提供商「%s」缺少 Base URL", id)
		}
		if len(p.Models) == 0 {
			// crush 会直接丢弃没有模型的 provider（load.go 的
			// "Skipping custom provider because the provider has no models"），
			// 静默接受等于让用户以为保存成功了。
			return fmt.Errorf("提供商「%s」还没有任何模型，至少添加一个", id)
		}
	}

	// 记录已存模型的原始配置（pricing / 推理开关要沿用）。
	//
	// **同名模型只保留第一条**：crush 会把 crushrc 里的 `model add` 与全局
	// JSON 的 models 数组合并成一份，于是同一个 id 出现两次。第一条来自
	// crushrc，带着用户在那里声明的完整能力（例如 reasoning.thinking =
	// toggleable）；后一条是我们上一轮写进 JSON 的，可能已经把 reasoning
	// 退化成了 never。取后者会把「能思考」一路抹平。
	for id, raw := range existing {
		m, _ := raw.(map[string]any)
		byModel := map[string]map[string]any{}
		if models, ok := m["models"].([]any); ok {
			for _, item := range models {
				mm, _ := item.(map[string]any)
				mid := asString(mm["id"])
				if mid == "" {
					continue
				}
				if _, dup := byModel[mid]; !dup {
					byModel[mid] = mm
				}
			}
		}
		existingModels[id] = byModel
	}

	for _, p := range patches {
		id := strings.TrimSpace(p.ID)
		apiType := normalizeAPIType(p.APIType)
		if apiType == "" {
			apiType = "completions"
		}

		models := make([]any, 0, len(p.Models))
		for _, mid := range p.Models {
			mid = strings.TrimSpace(mid)
			if mid == "" {
				continue
			}
			models = append(models, modelConfigFromSpec(mid, p.ModelMeta[mid], existingModels[id][mid]))
		}

		fields := map[string]any{
			"providers." + id + ".name":            firstNonEmpty(strings.TrimSpace(p.Name), id),
			"providers." + id + ".base_url":        strings.TrimSpace(p.BaseURL),
			"providers." + id + ".type":            apiType,
			"providers." + id + ".discover_models": false,
			"providers." + id + ".models":          models,
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := a.crush.SetConfigField(ctx, wsID, crushapi.ScopeGlobal, k, fields[k]); err != nil {
				return fmt.Errorf("写入 %s 失败：%w", k, err)
			}
		}

		// 密钥必须在本轮字段之后写：crush 的 provider-key 端点只认
		// `knownProviders` 里已有的 id，新 id 先调它是 500
		// （store.go:721 "provider with ID ... not found in known providers"）。
		// 上面的 providers.<id>.name/base_url 一写，这条 provider 就进了配置，
		// 端点才认得它。
		key := strings.TrimSpace(p.APIKey)
		if key != "" {
			// Anthropic 协议下「把密钥放进 Authorization」是 crush 约定俗成的
			// 写法：带 "Bearer " 前缀时它整串塞进 Authorization 头，否则走
			// x-api-key。OpenAI 兼容协议恒用 Bearer，不需要前缀。
			stored := key
			if apiType == "messages" && p.Auth == "bearer" {
				stored = "Bearer " + key
			}
			if err := a.crush.SetProviderKey(ctx, wsID, crushapi.ScopeGlobal, id, stored); err != nil {
				return fmt.Errorf("保存「%s」的 API Key 失败：%w", id, err)
			}
		} else if p.ClearKey {
			// 直接删字段而不是写空串：空串会留着一条 api_key: ""，
			// 下次读配置时又要靠判空绕过去。
			if err := a.crush.RemoveConfigField(ctx, wsID, crushapi.ScopeGlobal, "providers."+id+".api_key"); err != nil {
				return fmt.Errorf("清除「%s」的 API Key 失败：%w", id, err)
			}
		}
	}

	// 被移除的提供商：整个对象删掉，而不是打个 disable 标记。留一条
	// disable 记录会让它在下次编辑时又冒出来。
	removed := make([]string, 0, len(existing))
	for id := range existing {
		if !seen[id] {
			removed = append(removed, id)
		}
	}
	sort.Strings(removed)
	for _, id := range removed {
		if err := a.crush.RemoveConfigField(ctx, wsID, crushapi.ScopeGlobal, "providers."+id); err != nil {
			return fmt.Errorf("删除提供商「%s」失败：%w", id, err)
		}
	}

	if err := a.ensureAgentApplied(ctx, wsID, "重载模型"); err != nil {
		// 配置已经落盘了，重载失败不该让用户以为白存：把话说明白。
		return fmt.Errorf("配置已保存，但重载失败（重启 crush server 后生效）：%w", err)
	}
	return nil
}

// ---- 探测 ----

// providerRef 是「用已存的 provider」或「用一组临时参数」的联合入参，
// 与前端 `providerRef(form)` 一一对应。
type providerRef struct {
	ProviderID string `json:"provider_id"`
	BaseURL    string `json:"base_url"`
	APIKey     string `json:"api_key"`
	Auth       string `json:"auth"`
	APIType    string `json:"api_type"`
	ModelsPath string `json:"models_path"`
}

// resolved 是探测时的实际入参。
type resolved struct {
	base     string
	apiKey   string
	auth     string
	apiType  string
	listPath string
}

// resolve 把 providerRef 落成实际参数：优先用已存配置，请求体里的非空字段
// 覆盖它（表单还没保存时也能测）。
func (a *app) resolveRef(ctx context.Context, wsID string, ref providerRef) (resolved, error) {
	out := resolved{
		base:     strings.TrimSpace(ref.BaseURL),
		apiKey:   strings.TrimSpace(ref.APIKey),
		auth:     strings.TrimSpace(ref.Auth),
		apiType:  normalizeAPIType(ref.APIType),
		listPath: strings.TrimSpace(ref.ModelsPath),
	}
	if ref.ProviderID != "" {
		cfg, err := a.crush.GetWorkspaceRawConfig(ctx, wsID)
		if err != nil {
			return out, fmt.Errorf("读取当前配置失败：%w", err)
		}
		raw, _ := rawProviders(cfg)[ref.ProviderID].(map[string]any)
		if len(raw) == 0 {
			return out, fmt.Errorf("提供商「%s」不存在", ref.ProviderID)
		}
		if out.base == "" {
			out.base = asString(raw["base_url"])
		}
		if out.apiType == "" {
			out.apiType = normalizeAPIType(asString(raw["type"]))
		}
		if out.apiKey == "" {
			key := asString(raw["api_key"])
			if key == redactedValue {
				// 上游只回脱敏哨兵，拿不到真实密钥：留空让探测走只读目录，
				// 绝不能把 "[redacted]" 当密钥发给上游 API。
				key = ""
			}
			if strings.HasPrefix(key, "Bearer ") {
				out.apiKey = strings.TrimSpace(strings.TrimPrefix(key, "Bearer "))
				if out.auth == "" {
					out.auth = "bearer"
				}
			} else {
				out.apiKey = key
			}
		}
	}
	if out.apiType == "" {
		out.apiType = "completions"
	}
	if out.auth == "" {
		if out.apiType == "messages" {
			out.auth = "x-api-key"
		} else {
			out.auth = "bearer"
		}
	}
	if out.base == "" {
		return out, fmt.Errorf("请先填写 Base URL")
	}
	return out, nil
}

// stripVersionSuffix 去掉尾部的 /v1。
//
// 两个用途共用一条规则，因为它们必须一致：模型目录是 `{root}/v1/models`，
// base 若已带 /v1 会拼成 /v1/v1/models；对话是 `{base}/chat/completions`
// 或 `{base}/v1/messages`，同样怕重复。踩过的坑就是「列表拉得到、对话 404」
// 取决于用户填的地址带不带 /v1。
func stripVersionSuffix(base string) string {
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/v1")
	return strings.TrimRight(base, "/")
}

// gatewayModel 是模型目录里的一条（对应前端 GatewayModel）。
type gatewayModel struct {
	ID              string `json:"id"`
	DisplayName     string `json:"display_name,omitempty"`
	ContextLength   int64  `json:"context_length,omitempty"`
	MaxOutputTokens int64  `json:"max_output_tokens,omitempty"`
}

// modelsAttempt 是一次路径探测的记录（前端「高级」里展开看）。
type modelsAttempt struct {
	Path   string `json:"path"`
	Status int    `json:"status"`
	Note   string `json:"note"`
}

// modelsResult 是 POST /api/settings/models 的响应。
type modelsResult struct {
	Models   []gatewayModel  `json:"models"`
	Endpoint string          `json:"endpoint"`
	Status   int             `json:"status"`
	Detail   string          `json:"detail"`
	Raw      string          `json:"raw,omitempty"`
	Attempts []modelsAttempt `json:"attempts"`
	Auth     map[string]any  `json:"auth,omitempty"`
}

// listCandidates 按协议与地址给出要试的模型目录路径，去重后保持顺序。
func listCandidates(r resolved) []string {
	if r.listPath != "" {
		p := r.listPath
		if !strings.HasPrefix(p, "http://") && !strings.HasPrefix(p, "https://") {
			p = strings.TrimRight(r.base, "/") + "/" + strings.TrimLeft(p, "/")
		}
		return []string{p}
	}
	root := stripVersionSuffix(r.base)
	out := []string{
		strings.TrimRight(r.base, "/") + "/models",
		root + "/v1/models",
		root + "/models",
	}
	seen := map[string]bool{}
	uniq := out[:0]
	for _, p := range out {
		if seen[p] {
			continue
		}
		seen[p] = true
		uniq = append(uniq, p)
	}
	return uniq
}

// setAuthHeaders 按认证方式写请求头。
func setAuthHeaders(req *http.Request, r resolved) {
	if r.apiKey == "" {
		return
	}
	if r.auth == "bearer" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
		return
	}
	req.Header.Set("x-api-key", r.apiKey)
	// Anthropic 官方端点要版本头；多数中转无所谓，带上更不容易被拒。
	req.Header.Set("anthropic-version", "2023-06-01")
}

// probeClient 是不走代理的短超时客户端：探测是本机发起的直连，套上用户配的
// HTTP 代理反而更常失败。
func probeClient() *http.Client {
	return &http.Client{Timeout: llmProbeTimeout}
}

// fetchCatalog 逐个候选路径问一次模型目录，401/403 时换一种认证方式重试。
//
// 认证方式选错是最常见的一类 401：密钥是真有效的，只是被放进了另一个请求头。
// 这里换一次能直接告诉用户「该用 Bearer」，否则对话时就是整场 401——
// 对话没有重试的机会。
func (a *app) fetchCatalog(ctx context.Context, r resolved) modelsResult {
	res := modelsResult{Endpoint: r.base, Models: []gatewayModel{}}
	client := probeClient()
	cands := listCandidates(r)

	for _, url := range cands {
		try := func(auth string) (*http.Response, []byte, error) {
			probe := r
			probe.auth = auth
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return nil, nil, err
			}
			req.Header.Set("Accept", "application/json")
			setAuthHeaders(req, probe)
			resp, err := client.Do(req)
			if err != nil {
				return nil, nil, err
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, llmReadLimit))
			return resp, body, readErr
		}

		resp, body, err := try(r.auth)
		if err != nil {
			res.Attempts = append(res.Attempts, modelsAttempt{Path: url, Status: 0, Note: "请求失败：" + err.Error()})
			continue
		}
		switched := ""
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && r.apiKey != "" {
			alt := "bearer"
			if r.auth == "bearer" {
				alt = "x-api-key"
			}
			if resp2, body2, err2 := try(alt); err2 == nil {
				if resp2.StatusCode == http.StatusOK {
					resp, body, switched = resp2, body2, alt
				}
			}
		}

		note := resp.Status
		models, parseErr := parseModelList(body)
		if resp.StatusCode != http.StatusOK {
			if parseErr != nil && len(body) > 0 {
				note += " / 响应不是模型列表"
			}
			res.Attempts = append(res.Attempts, modelsAttempt{Path: url, Status: resp.StatusCode, Note: note})
			if res.Status == 0 {
				res.Status = resp.StatusCode
				res.Detail = describeStatus(resp.StatusCode, body)
				if len(body) > 0 && len(body) < 400 {
					res.Raw = string(body)
				}
			}
			continue
		}
		if parseErr != nil {
			res.Attempts = append(res.Attempts, modelsAttempt{Path: url, Status: resp.StatusCode, Note: "不是合法的模型列表：" + parseErr.Error()})
			if res.Detail == "" {
				res.Detail = url + " 返回了内容，但不是模型列表"
				if len(body) > 0 && len(body) < 400 {
					res.Raw = string(body)
				}
			}
			continue
		}
		if len(models) == 0 {
			res.Attempts = append(res.Attempts, modelsAttempt{Path: url, Status: resp.StatusCode, Note: "200 但列表为空"})
			continue
		}
		res.Attempts = append(res.Attempts, modelsAttempt{Path: url, Status: resp.StatusCode, Note: fmt.Sprintf("200，%d 个模型", len(models))})
		res.Models = models
		res.Status = resp.StatusCode
		res.Detail = ""
		res.Endpoint = url
		auth := map[string]any{"header": r.auth}
		if switched != "" {
			auth["switched_to"] = switched
			res.Detail = fmt.Sprintf("按 %s 被拒，换 %s 才成功", r.auth, switched)
		}
		res.Auth = auth
		return res
	}

	if len(res.Attempts) > 0 && res.Status == 0 {
		last := res.Attempts[len(res.Attempts)-1]
		res.Status = last.Status
		res.Detail = last.Note
	}
	if res.Detail == "" {
		res.Detail = "没找到模型目录：可以手动填写模型 ID"
	}
	return res
}

// parseModelList 解析各家网关的模型目录。OpenAI 风格是 {"data":[{...}]}，
// 也有直接回数组或 {"models":[{...}]} 的，都收。
func parseModelList(body []byte) ([]gatewayModel, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("响应为空")
	}

	var raw []map[string]any
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return nil, err
		}
	case '{':
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, err
		}
		for _, key := range []string{"data", "models", "items", "result"} {
			if arr, ok := obj[key].([]any); ok {
				for _, item := range arr {
					if m, ok := item.(map[string]any); ok {
						raw = append(raw, m)
					}
				}
				break
			}
		}
		if raw == nil {
			return nil, fmt.Errorf("没有 data 字段")
		}
	default:
		return nil, fmt.Errorf("既不是数组也不是对象")
	}

	out := make([]gatewayModel, 0, len(raw))
	for _, m := range raw {
		id := asString(m["id"])
		if id == "" {
			// 少数网关把模型名放在 name 或 model 上。
			id = firstNonEmpty(asString(m["model"]), asString(m["name"]))
		}
		if id == "" {
			continue
		}
		gm := gatewayModel{ID: id, DisplayName: asString(m["display_name"])}
		if gm.DisplayName == "" {
			gm.DisplayName = asString(m["name"])
		}
		gm.ContextLength = firstInt64(m["context_length"], m["context_window"], m["max_context_length"])
		gm.MaxOutputTokens = firstInt64(m["max_output_tokens"], m["max_completion_tokens"], m["output_token_limit"])
		out = append(out, gm)
	}
	return out, nil
}

// describeStatus 把状态码翻成一句能照着做的事。
func describeStatus(status int, body []byte) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "认证被拒（401/403）：检查 API Key 是否填对、认证方式是否该换成另一种"
	case http.StatusNotFound:
		return "路径不存在（404）：Base URL 可能少了或多了 /v1"
	case http.StatusTooManyRequests:
		return "被限流（429）：稍后再试"
	}
	if status >= 500 {
		return fmt.Sprintf("上游错误（%d）：服务端暂时不可用", status)
	}
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 160 {
		snippet = snippet[:160] + "…"
	}
	if snippet == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d：%s", status, snippet)
}

// probeResult 是 POST /api/settings/verify 的响应（对应前端 ProbeResult）。
type probeResult struct {
	OK        bool   `json:"ok"`
	Endpoint  string `json:"endpoint"`
	Method    string `json:"method"`
	Status    int    `json:"status"`
	LatencyMs int64  `json:"latency_ms"`
	Detail    string `json:"detail"`
	// AuthSwitchedTo 非空表示按配置的认证方式被拒、换成它才通。
	AuthSwitchedTo string `json:"auth_switched_to,omitempty"`
}

// verifyModel 发一次极小的对话请求，确认这个模型 ID 真的能用。
//
// 与拉目录不同，这一步按**协议**打不同端点：messages → /v1/messages，
// completions → /chat/completions，responses → /responses。max_tokens 给 1，
// 尽量不花钱。
func (a *app) verifyModel(ctx context.Context, r resolved, model string) probeResult {
	client := probeClient()
	endpoint, body := chatRequest(r, model)
	res := probeResult{Endpoint: endpoint, Method: http.MethodPost}

	send := func(auth string) (*http.Response, []byte, error) {
		probe := r
		probe.auth = auth
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		setAuthHeaders(req, probe)
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return resp, data, readErr
	}

	start := time.Now()
	resp, data, err := send(r.auth)
	res.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Detail = "请求失败：" + err.Error()
		return res
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && r.apiKey != "" {
		alt := "bearer"
		if r.auth == "bearer" {
			alt = "x-api-key"
		}
		if resp2, data2, err2 := send(alt); err2 == nil && resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
			resp, data = resp2, data2
			res.AuthSwitchedTo = alt
		}
	}
	res.Status = resp.StatusCode
	res.OK = resp.StatusCode >= 200 && resp.StatusCode < 300
	if res.OK {
		res.Detail = fmt.Sprintf("可用（%d ms）", res.LatencyMs)
		if res.AuthSwitchedTo != "" {
			res.Detail += "；认证方式应改成 " + res.AuthSwitchedTo
		}
		return res
	}
	res.Detail = describeStatus(resp.StatusCode, data)
	return res
}

// chatRequest 按协议给出探测端点与最小请求体。
func chatRequest(r resolved, model string) (string, map[string]any) {
	base := strings.TrimRight(r.base, "/")
	switch r.apiType {
	case "messages":
		return stripVersionSuffix(base) + "/v1/messages", map[string]any{
			"model":      model,
			"max_tokens": 1,
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		}
	case "responses":
		return base + "/responses", map[string]any{
			"model":             model,
			"input":             "hi",
			"max_output_tokens": 16,
		}
	default:
		return base + "/chat/completions", map[string]any{
			"model":      model,
			"max_tokens": 1,
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		}
	}
}

// ---- 小工具 ----

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}

func firstInt64(values ...any) int64 {
	for _, v := range values {
		if n := asInt64(v); n > 0 {
			return n
		}
	}
	return 0
}

func defaultInt64(v, fallback int64) int64 {
	if v > 0 {
		return v
	}
	return fallback
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// maskKey 只吐尾四位：密钥不该以任何形式回到浏览器。
func maskKey(key string) string {
	if len(key) <= 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}

// ---- HTTP ----

// handleSettingsModels 是 POST /api/settings/models：拉一个提供商的模型目录。
// 请求体是 providerRef（表单没保存时也能拉，见 resolveRef）。
func (a *app) handleSettingsModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	var ref providerRef
	if err := json.NewDecoder(r.Body).Decode(&ref); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeErr(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	res, err := a.resolveRef(ctx, wsID, ref)
	if err != nil {
		// 表单刚填一半就点「拉取」是常态：把话说明白比 500 更有用。
		writeJSON(w, modelsResult{
			Models: []gatewayModel{},
			Detail: err.Error(),
		})
		return
	}
	writeJSON(w, a.fetchCatalog(ctx, res))
}

// handleSettingsVerify 是 POST /api/settings/verify：拿一个模型 ID 发一次
// 极小的对话请求，确认它真的能用。
func (a *app) handleSettingsVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	var body struct {
		providerRef
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, "请求体格式错误", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Model) == "" {
		writeJSON(w, probeResult{Detail: "请先填写模型 ID"})
		return
	}
	wsID, _, err := a.workspace(ctx)
	if err != nil {
		writeJSON(w, probeResult{Detail: err.Error()})
		return
	}
	res, err := a.resolveRef(ctx, wsID, body.providerRef)
	if err != nil {
		writeJSON(w, probeResult{Detail: err.Error()})
		return
	}
	writeJSON(w, a.verifyModel(ctx, res, strings.TrimSpace(body.Model)))
}
