package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/store/group"
	"gobot/store/modelwin"
	"gobot/store/provider"
)

// ModelInfo 单个模型信息
type ModelInfo struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	OwnedBy       string `json:"owned_by"`
	ContextWindow int    `json:"context_window"`
}

// 内置已知模型上下文窗口 (token)，仅作离线兜底。
//
// 数值来源规则(B21)：
//   - 标 models.dev@2026-12-12 的条目按该日拉取的目录核对，
//     provider 取本地实际使用的同名/映射 provider；
//   - 无法用目录核对的条目保留 B7 旧值并注明“未核实”，不凭印象改；
//   - 0 表示非对话模型，不参与上下文压缩。
//
// 在线时 models.dev 目录优先于本表；本表只在断网/缓存缺失时兜底。
var knownContextWindows = map[string]int{
	// ---- models.dev@2026-12-12 核对(alibaba / alibaba-token-plan) ----
	"qwen3.7-max":            1000000, // models.dev@2026-12-12 alibaba
	"qwen3.8-max":            1000000, // models.dev@2026-12-12 alibaba
	"qwen3.6-flash":          1000000, // models.dev@2026-12-12 alibaba
	"qwen3.7-plus":           1000000, // models.dev@2026-12-12 alibaba
	"qwen3.8-flash":          1000000, // models.dev@2026-12-12 alibaba
	"qwen4-max":              1000000, // models.dev@2026-12-12 alibaba
	"qwen-plus":              1000000, // models.dev@2026-12-12 alibaba
	"glm-5.2":                1000000, // models.dev@2026-12-12 alibaba
	"glm-5.4":                1048576, // models.dev@2026-12-12 alibaba
	"deepseek-v4-pro":        1048576, // models.dev@2026-12-12 deepseek
	"deepseek-v4-flash":      1048576, // models.dev@2026-12-12 deepseek
	"deepseek-v4-flash-0731": 1000000, // models.dev@2026-12-12 alibaba(deepseek 无此 id)
	"deepseek-v4.1-flash":    1000000, // models.dev@2026-12-12 alibaba-token-plan
	"kimi-k3":                1048576, // models.dev@2026-12-12 moonshotai
	"moonshotai/kimi-k3":     1048576, // models.dev@2026-12-12 moonshotai
	"kimi-k2":                131072,  // models.dev@2026-12-12 llmgateway(目录仅此一处)

	// ---- 以下保留 B7 旧值，未用 models.dev 核对(表中无对应 id 或暂无依据) ----
	"deepseek-chat":     65536,   // 未核实(B7 旧值)
	"deepseek-reasoner": 65536,   // 未核实(B7 旧值)
	"deepseek-v3":       65536,   // 未核实(B7 旧值)
	"gpt-4o":            128000,  // 未核实(B7 旧值)
	"gpt-4o-mini":       128000,  // 未核实(B7 旧值)
	"gpt-4-turbo":       128000,  // 未核实(B7 旧值)
	"gpt-4":             8192,    // 未核实(B7 旧值)
	"gpt-3.5-turbo":     16385,   // 未核实(B7 旧值)
	"claude-3-5-sonnet": 200000,  // 未核实(B7 旧值)
	"claude-3-opus":     200000,  // 未核实(B7 旧值)
	"claude-sonnet-4":   200000,  // 未核实(B7 旧值)
	"claude-opus-4":     200000,  // 未核实(B7 旧值)
	"qwen-max":          32768,   // 未核实(B7 旧值)
	"qwen-turbo":        1000000, // 未核实(B7 旧值；目录无此 id 的 alibaba 条目)
	"glm-4":             128000,  // 未核实(B7 旧值；目录无 glm-4)
	"glm-4-plus":        128000,  // 未核实(B7 旧值)
	"moonshot-v1-32k":   32768,   // 未核实(B7 旧值)
	"gemini-1.5-pro":    2097152, // 未核实(B7 旧值)
	"mistral-large":     32000,   // 未核实(B7 旧值)
	"llama-3.1-405b":    131072,  // 未核实(B7 旧值)

	// ---- 非对话模型：显示“非对话模型”，不参与压缩 ----
	"wan2.7-image":     0,
	"wan2.7-image-pro": 0,
}

// ModelRegistry 管理多个模型提供商与当前模型
type ModelRegistry struct {
	mu    sync.RWMutex
	store *provider.Store
	group *group.Store
	cfg   *core.AIConfig
	http  *http.Client
	// 已拉取的各 provider 模型列表
	modelsCache map[string][]ModelInfo
	// 各 provider 当前模型
	modelsByProvider map[string]string
	// 各 provider 上下文窗口覆盖(provider 级)
	ctxByProvider map[string]int
	// 用户组模型覆盖 (master/admin/member)
	groupModels map[string]string
	// 手动 per-model 覆盖(/model ctx)，model id(小写) → token
	manual map[string]int
	// 串行化手动覆盖的读改写与落盘，避免并发命令互相覆盖
	manualMu sync.Mutex
	// 手动覆盖的持久化存储；nil 时仅内存生效
	wins *modelwin.Store
	// models.dev 目录缓存；nil 时退回内置表与默认值
	catalog *catalogCache
	// 已打印过默认值回退日志的模型，避免每条请求刷屏
	fallbackLogged map[string]bool
}

func NewModelRegistry(cfg *core.AIConfig) *ModelRegistry {
	return &ModelRegistry{
		cfg:              cfg,
		http:             &http.Client{Timeout: 30 * time.Second},
		modelsCache:      make(map[string][]ModelInfo),
		modelsByProvider: make(map[string]string),
		ctxByProvider:    make(map[string]int),
		groupModels:      make(map[string]string),
		manual:           make(map[string]int),
		catalog:          &catalogCache{},
		fallbackLogged:   make(map[string]bool),
	}
}

// SetWindowStore 注入手动窗口覆盖的持久化存储并加载已有覆盖。
// 加载失败只打 WARN：启动不因为一个可选文件失败。
func (r *ModelRegistry) SetWindowStore(st *modelwin.Store) {
	r.mu.Lock()
	r.wins = st
	r.mu.Unlock()
	if st == nil {
		return
	}
	loaded, err := st.Load()
	if err != nil {
		log.Printf("[ai] model_window_overrides load_failed err=%v", err)
		return
	}
	r.manualMu.Lock()
	r.mu.Lock()
	for k, v := range loaded {
		r.manual[k] = v
	}
	r.mu.Unlock()
	r.manualMu.Unlock()
	if len(loaded) > 0 {
		log.Printf("[ai] model_window_overrides loaded=%d", len(loaded))
	}
}

func (r *ModelRegistry) SetStore(st *provider.Store) { r.store = st }

// SetGroupStore 设置用户组模型存储
func (r *ModelRegistry) SetGroupStore(st *group.Store) {
	r.group = st
	if st != nil {
		if m, err := st.Load(); err == nil {
			r.mu.Lock()
			r.groupModels["master"] = m.Master
			r.groupModels["admin"] = m.Admin
			r.groupModels["member"] = m.Member
			r.mu.Unlock()
		}
	}
}

// ModelForLevel 返回指定用户组的模型(未覆盖则用当前 provider 模型)
func (r *ModelRegistry) ModelForLevel(level userLevel) string {
	r.mu.RLock()
	over, ok := r.groupModels[levelKey(level)]
	r.mu.RUnlock()
	if ok && over != "" {
		return over
	}
	p, err := r.CurrentProvider()
	if err != nil {
		return ""
	}
	return p.Model
}

// pinForLevel 只读取一次当前 provider，将模型、连接参数和预算绑定到同一快照。
func (r *ModelRegistry) pinForLevel(ctx context.Context, level userLevel) (context.Context, error) {
	p, err := r.CurrentProvider()
	if err != nil {
		return ctx, err
	}
	r.mu.RLock()
	model := r.groupModels[levelKey(level)]
	r.mu.RUnlock()
	if model == "" {
		model = p.Model
	}
	window, _ := r.resolveWindow(p.Name, model)
	ctx = WithModelOverride(ctx, model)
	return context.WithValue(ctx, endpointKey{}, requestEndpoint{p.BaseURL, p.APIKey, model, p.Proxy, window, p.Name}), nil
}

// SetGroupModel 为用户组设置默认模型
func (r *ModelRegistry) SetGroupModel(level userLevel, model string) error {
	if r.group == nil {
		return fmt.Errorf("用户组存储未初始化")
	}
	model, _ = r.ResolveModelID(model)
	key := levelKey(level)
	r.mu.Lock()
	r.groupModels[key] = model
	r.mu.Unlock()
	m, err := r.group.Load()
	if err != nil {
		return err
	}
	switch level {
	case levelMaster:
		m.Master = model
	case levelAdmin:
		m.Admin = model
	default:
		m.Member = model
	}
	return r.group.Save(m)
}

// GroupModelsRender 渲染各组模型配置
func (r *ModelRegistry) GroupModelsRender() string {
	p, err := r.CurrentProvider()
	if err != nil {
		return "未配置提供商"
	}
	base := p.Model
	r.mu.RLock()
	master := r.groupModels["master"]
	admin := r.groupModels["admin"]
	member := r.groupModels["member"]
	r.mu.RUnlock()
	line := func(name, m string) string {
		if m == "" {
			m = base
		}
		return fmt.Sprintf("%s: %s", name, m)
	}
	return fmt.Sprintf("👥 用户组模型配置:\n%s\n%s\n%s\n\n全局默认: %s\n可用 /model group <组> <模型ID> 设置", line("主人", master), line("管理员", admin), line("普通成员", member), base)
}

func levelKey(l userLevel) string {
	switch l {
	case levelMaster:
		return "master"
	case levelAdmin:
		return "admin"
	default:
		return "member"
	}
}

// InitFromConfig 用 config.yaml 的单一 AI 配置作为初始 provider(若 store 为空)
func (r *ModelRegistry) InitFromConfig() error {
	if r.store == nil {
		return nil
	}
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	// 已有数据则加载
	if len(d.Providers) > 0 {
		r.mu.Lock()
		for _, p := range d.Providers {
			r.modelsByProvider[p.Name] = p.Model
		}
		r.mu.Unlock()
		return nil
	}
	// store 为空且 config 有 base_url 时导入
	if r.cfg.BaseURL != "" {
		p := provider.Provider{
			Name:    "default",
			BaseURL: r.cfg.BaseURL,
			APIKey:  r.cfg.APIKey,
			Model:   r.cfg.Model,
		}
		d.Providers = append(d.Providers, p)
		d.Current = "default"
		if err := r.store.Save(d); err != nil {
			return err
		}
		r.mu.Lock()
		r.modelsByProvider["default"] = r.cfg.Model
		r.mu.Unlock()
	}
	return nil
}

// Providers 返回所有 provider(排序)
func (r *ModelRegistry) Providers() []provider.Provider {
	if r.store == nil {
		return nil
	}
	d, _ := r.store.Load()
	if d == nil {
		return nil
	}
	out := make([]provider.Provider, len(d.Providers))
	copy(out, d.Providers)
	return out
}

// CurrentProvider 当前 provider
func (r *ModelRegistry) CurrentProvider() (*provider.Provider, error) {
	if r.store == nil {
		return nil, fmt.Errorf("provider store 未初始化")
	}
	d, err := r.store.Load()
	if err != nil {
		return nil, err
	}
	if d.Current == "" && len(d.Providers) > 0 {
		d.Current = d.Providers[0].Name
	}
	for i := range d.Providers {
		if d.Providers[i].Name == d.Current {
			return &d.Providers[i], nil
		}
	}
	return nil, fmt.Errorf("当前 provider 不存在")
}

// EffectiveModels 返回主人/管理员/普通成员各自实际使用的模型。
// 未做用户组覆盖时等于当前 provider 的默认模型; 供运行时自述使用。
func (r *ModelRegistry) EffectiveModels() map[string]string {
	out := map[string]string{}
	p, err := r.CurrentProvider()
	if err != nil {
		return out
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, key := range []string{"master", "admin", "member"} {
		model := r.groupModels[key]
		if model == "" {
			model = p.Model
		}
		out[key] = model
	}
	return out
}

// AddProvider 添加提供商; replace=true 覆盖已有
func (r *ModelRegistry) AddProvider(p provider.Provider, replace bool) error {
	if r.store == nil {
		return fmt.Errorf("provider store 未初始化")
	}
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	found := false
	for i := range d.Providers {
		if d.Providers[i].Name == p.Name {
			if !replace {
				return fmt.Errorf("provider %s 已存在, 可用 /provider add %s ... force 覆盖", p.Name, p.Name)
			}
			d.Providers[i] = p
			found = true
			break
		}
	}
	if !found {
		d.Providers = append(d.Providers, p)
	}
	// 添加后自动切换为新 provider(便于立即查看/使用其模型)
	d.Current = p.Name
	if err := r.store.Save(d); err != nil {
		return err
	}
	r.mu.Lock()
	r.modelsByProvider[p.Name] = p.Model
	r.mu.Unlock()
	return nil
}

// RemoveProvider 移除提供商
func (r *ModelRegistry) RemoveProvider(name string) error {
	if r.store == nil {
		return fmt.Errorf("provider store 未初始化")
	}
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	idx := -1
	for i := range d.Providers {
		if d.Providers[i].Name == name {
			idx = i
			break
		}
	}
	if idx == -1 {
		return fmt.Errorf("provider %s 不存在", name)
	}
	d.Providers = append(d.Providers[:idx], d.Providers[idx+1:]...)
	if d.Current == name {
		if len(d.Providers) > 0 {
			d.Current = d.Providers[0].Name
		} else {
			d.Current = ""
		}
	}
	if err := r.store.Save(d); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.modelsByProvider, name)
	delete(r.modelsCache, name)
	delete(r.ctxByProvider, name)
	r.mu.Unlock()
	return nil
}

// SetProviderProxy 设置 provider 的代理(空则清除)
func (r *ModelRegistry) SetProviderProxy(name, proxy string) error {
	if r.store == nil {
		return fmt.Errorf("provider store 未初始化")
	}
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	found := false
	for i := range d.Providers {
		if d.Providers[i].Name == name {
			d.Providers[i].Proxy = proxy
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("provider %s 不存在", name)
	}
	return r.store.Save(d)
}

// SwitchProvider 切换当前提供商
func (r *ModelRegistry) SwitchProvider(name string) error {
	if r.store == nil {
		return fmt.Errorf("provider store 未初始化")
	}
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	found := false
	for i := range d.Providers {
		if d.Providers[i].Name == name {
			d.Current = name
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("provider %s 不存在", name)
	}
	if err := r.store.Save(d); err != nil {
		return err
	}
	// 切换后清空该 provider 的模型缓存, 下次 /model list 强制重新拉取
	r.mu.Lock()
	delete(r.modelsCache, name)
	r.mu.Unlock()
	return nil
}

// Current 当前 provider 的当前模型
func (r *ModelRegistry) Current() string {
	p, err := r.CurrentProvider()
	if err != nil {
		return ""
	}
	return p.Model
}

// SetCurrentModel 切换当前 provider 的模型
func (r *ModelRegistry) SetCurrentModel(id string) error {
	if r.store == nil {
		return fmt.Errorf("provider store 未初始化")
	}
	id, _ = r.ResolveModelID(id)
	d, err := r.store.Load()
	if err != nil {
		return err
	}
	found := false
	for i := range d.Providers {
		if d.Providers[i].Name == d.Current {
			d.Providers[i].Model = id
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("当前 provider 不存在")
	}
	if err := r.store.Save(d); err != nil {
		return err
	}
	r.mu.Lock()
	r.modelsByProvider[d.Current] = id
	r.mu.Unlock()
	return nil
}

// ---- 上下文窗口解析 ----

// WindowSource 标识一个上下文窗口数值的来源。显示时必须带上它，
// 不许把默认值伪装成查到的事实。
type WindowSource string

const (
	// WindowSourceNone 表示非对话模型，没有可用的上下文窗口。
	WindowSourceNone WindowSource = "none"
	// WindowSourceManual 来自 /model ctx 的 per-model 覆盖。
	WindowSourceManual WindowSource = "manual"
	// WindowSourceProvider 来自 provider 上报(API 字段或 provider 级覆盖)。
	WindowSourceProvider WindowSource = "provider"
	// WindowSourceCatalog 来自 models.dev 目录缓存。
	WindowSourceCatalog WindowSource = "models.dev"
	// WindowSourceBuiltin 来自内置离线表。
	WindowSourceBuiltin WindowSource = "builtin"
	// WindowSourceDefault 来自 ai.default_context_window。
	WindowSourceDefault WindowSource = "default"
)

// Label 返回中/英文标注，用中文括号包裹后拼进列表。
func (s WindowSource) Label() string {
	switch s {
	case WindowSourceManual:
		return "手动"
	case WindowSourceProvider:
		return "provider"
	case WindowSourceCatalog:
		return "models.dev"
	case WindowSourceBuiltin:
		return "内置表"
	case WindowSourceDefault:
		return "默认"
	default:
		return "无"
	}
}

// windowInfo 是解析结果的完整形态；显示需要 Detail 来标明目录里的
// 具体 provider，运行时只需要窗口值与来源。
type windowInfo struct {
	Window int
	Source WindowSource
	Detail string
}

// resolveWindow 是唯一判定入口：显示路径与运行时路径都必须调用它。
// 顺序固定为：手动覆盖 → provider 上报 → models.dev → 内置表 → 默认值。
func (r *ModelRegistry) resolveWindow(providerName, model string) (int, WindowSource) {
	info := r.resolveWindowInfo(providerName, model)
	return info.Window, info.Source
}

// ResolveWindow 是 resolveWindow 的导出包装，供命令与测试核对
// “列表显示值”和“运行时值”是否一致。
func (r *ModelRegistry) ResolveWindow(providerName, model string) (int, WindowSource) {
	return r.resolveWindow(providerName, model)
}

func (r *ModelRegistry) resolveWindowInfo(providerName, model string) windowInfo {
	model = strings.TrimSpace(model)
	if model == "" {
		return windowInfo{Window: r.defaultWindow(), Source: WindowSourceDefault}
	}
	// 非对话模型没有上下文窗口，也不参与压缩；手动覆盖也不改变这一点。
	if cat, ok := r.catalogModel(providerName, model); ok && !cat.Conversational() {
		return windowInfo{Source: WindowSourceNone}
	}
	if isNonChatModel(model) {
		return windowInfo{Source: WindowSourceNone}
	}

	r.mu.RLock()
	manual, hasManual := r.manual[strings.ToLower(model)]
	providerWin, hasProvider := r.ctxByProvider[providerName]
	apiWin := 0
	for _, m := range r.modelsCache[providerName] {
		if m.ID == model && m.ContextWindow > 0 {
			apiWin = m.ContextWindow
			break
		}
	}
	r.mu.RUnlock()

	if hasManual && manual > 0 {
		return windowInfo{Window: manual, Source: WindowSourceManual}
	}
	if apiWin > 0 {
		// provider /models 自己上报的字段，是事实而不是推断。
		return windowInfo{Window: apiWin, Source: WindowSourceProvider}
	}
	if hasProvider && providerWin > 0 {
		return windowInfo{Window: providerWin, Source: WindowSourceProvider}
	}
	if cat, ok := r.catalogModel(providerName, model); ok && cat.Context > 0 {
		return windowInfo{Window: cat.Context, Source: WindowSourceCatalog, Detail: cat.Provider}
	}
	if w, ok := builtinWindow(model); ok {
		return windowInfo{Window: w, Source: WindowSourceBuiltin}
	}
	return windowInfo{Window: r.defaultWindow(), Source: WindowSourceDefault}
}

// defaultWindow 返回 ai.default_context_window；未配置时用 1M。
func (r *ModelRegistry) defaultWindow() int {
	if r.cfg != nil && r.cfg.DefaultContextWindow > 0 {
		return r.cfg.DefaultContextWindow
	}
	return 1048576
}

// builtinWindow 先精确匹配，再按最长前缀匹配(“qwen3.8-flash-xxx” 命中
// “qwen3.8-flash”)。前缀后必须是分隔符，避免 gpt-4 误配 gpt-4o。
func builtinWindow(model string) (int, bool) {
	key := strings.ToLower(strings.TrimSpace(model))
	if w, ok := knownContextWindows[key]; ok {
		return w, true
	}
	bestKey := ""
	for k := range knownContextWindows {
		if len(k) >= len(key) || !strings.HasPrefix(key, k) {
			continue
		}
		sep := key[len(k)]
		if sep != '-' && sep != '.' && sep != ':' && sep != '@' && sep != '/' {
			continue
		}
		if len(k) > len(bestKey) {
			bestKey = k
		}
	}
	if bestKey == "" {
		return 0, false
	}
	return knownContextWindows[bestKey], true
}

// nonChatPrefixes 是没有文本输出能力的模型族：显示“非对话模型”，
// 不参与上下文压缩。目录里能查到 modalities 时以目录为准。
var nonChatPrefixes = []string{"wan", "qwen-image-", "qwen-audio-"}

func isNonChatModel(model string) bool {
	id := strings.ToLower(model)
	for _, p := range nonChatPrefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// DescribeWindow 返回可直接拼进列表的“值（来源）”文本。
func (r *ModelRegistry) DescribeWindow(providerName, model string) string {
	info := r.resolveWindowInfo(providerName, model)
	return formatWindow(info)
}

func formatWindow(info windowInfo) string {
	switch info.Source {
	case WindowSourceNone:
		return "非对话模型（不参与上下文压缩）"
	case WindowSourceCatalog:
		if info.Detail != "" {
			return fmt.Sprintf("%d（%s:%s）", info.Window, info.Source.Label(), info.Detail)
		}
		return fmt.Sprintf("%d（%s）", info.Window, info.Source.Label())
	default:
		return fmt.Sprintf("%d（%s）", info.Window, info.Source.Label())
	}
}

// ContextWindow 当前 provider 当前模型的上下文窗口
func (r *ModelRegistry) ContextWindow() int {
	p, err := r.CurrentProvider()
	if err != nil {
		win, _ := r.resolveWindow("", "")
		return win
	}
	win, _ := r.resolveWindow(p.Name, p.Model)
	return win
}

// ContextWindowFor 运行时路径：与列表显示共用 resolveWindow。
func (r *ModelRegistry) ContextWindowFor(model string) int {
	p, err := r.CurrentProvider()
	if err != nil {
		win, _ := r.resolveWindow("", model)
		return win
	}
	if model == "" {
		model = p.Model
	}
	win, src := r.resolveWindow(p.Name, model)
	if src == WindowSourceDefault {
		r.noteDefaultFallback(model, win)
	}
	return win
}

// noteDefaultFallback 在运行时用到默认值时留一行 INFO(每个模型一次)。
func (r *ModelRegistry) noteDefaultFallback(model string, win int) {
	key := strings.ToLower(strings.TrimSpace(model))
	r.mu.Lock()
	if r.fallbackLogged[key] {
		r.mu.Unlock()
		return
	}
	r.fallbackLogged[key] = true
	r.mu.Unlock()
	log.Printf("[ai] context_window fallback model=%s using=%d source=default", model, win)
}

// SetContextWindow 为当前 provider 记录上下文窗口(provider 级覆盖)
func (r *ModelRegistry) SetContextWindow(name string, win int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctxByProvider[name] = win
}

// SetManualWindow 记录一个模型的 per-model 覆盖并持久化。
func (r *ModelRegistry) SetManualWindow(model string, tokens int) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("模型 ID 不能为空")
	}
	if tokens <= 0 {
		return fmt.Errorf("上下文窗口必须为正整数")
	}
	r.manualMu.Lock()
	defer r.manualMu.Unlock()
	key := strings.ToLower(model)
	r.mu.Lock()
	prev, had := r.manual[key]
	r.manual[key] = tokens
	st := r.wins
	snapshot := make(map[string]int, len(r.manual))
	for k, v := range r.manual {
		snapshot[k] = v
	}
	r.mu.Unlock()
	if st == nil {
		return nil // 仅内存生效；测试与未配置存储时可用
	}
	if err := st.Save(snapshot); err != nil {
		r.mu.Lock()
		if had {
			r.manual[key] = prev
		} else {
			delete(r.manual, key)
		}
		r.mu.Unlock()
		return fmt.Errorf("保存手动覆盖失败: %w", err)
	}
	return nil
}

// ManualWindows 返回当前 per-model 手动覆盖的副本(展示用)。
func (r *ModelRegistry) ManualWindows() map[string]int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]int, len(r.manual))
	for k, v := range r.manual {
		out[k] = v
	}
	return out
}

// Endpoint 返回当前 provider 的连接参数, 供 Client 使用
func (r *ModelRegistry) Endpoint() (baseURL, apiKey, model string, err error) {
	p, err := r.CurrentProvider()
	if err != nil {
		return "", "", "", err
	}
	return p.BaseURL, p.APIKey, p.Model, nil
}

// EndpointEx 返回当前 provider 的连接参数(含代理)
func (r *ModelRegistry) EndpointEx() (baseURL, apiKey, model, proxy string, err error) {
	p, err := r.CurrentProvider()
	if err != nil {
		return "", "", "", "", err
	}
	return p.BaseURL, p.APIKey, p.Model, p.Proxy, nil
}

// Fetch 从当前 provider 拉取模型列表
func (r *ModelRegistry) Fetch(ctx context.Context) ([]ModelInfo, error) {
	p, err := r.CurrentProvider()
	if err != nil {
		return nil, err
	}
	return r.FetchFor(ctx, p)
}

// FetchFor 从指定 provider 拉取模型列表
func (r *ModelRegistry) FetchFor(ctx context.Context, p *provider.Provider) ([]ModelInfo, error) {
	client := httpClientFor(p.Proxy, 30*time.Second)
	defer client.CloseIdleConnections()
	body, err := requestModelMethod(ctx, client, http.MethodGet, p.BaseURL+"/models", p.APIKey, nil)
	if err != nil {
		return nil, fmt.Errorf("请求模型列表: %w", err)
	}
	var result struct {
		Data []ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("解析模型列表: %w", err)
	}
	// 不再在这里用“猜”的值填 ContextWindow：未收录模型保持 0，
	// 由 Render/运行时统一走 resolveWindow，并带上来源标注。
	for i := range result.Data {
		if result.Data[i].ContextWindow < 0 {
			result.Data[i].ContextWindow = 0
		}
	}
	r.mu.Lock()
	r.modelsCache[p.Name] = result.Data
	if len(result.Data) > 0 {
		r.modelsByProvider[p.Name] = p.Model
	}
	r.mu.Unlock()
	return result.Data, nil
}

// List 当前 provider 的模型列表
func (r *ModelRegistry) List() []ModelInfo {
	p, err := r.CurrentProvider()
	if err != nil {
		return nil
	}
	r.mu.RLock()
	out := make([]ModelInfo, len(r.modelsCache[p.Name]))
	copy(out, r.modelsCache[p.Name])
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ResolveModelID 把用户输入的模型 ID 对齐到已拉取列表中的规范写法。
// 精确匹配优先，其次大小写不敏感匹配；命中时返回 provider 上报的大小写
// （如 deepseek-ai/DeepSeek-V4.1-Flash），未命中时返回去空白后的原输入。
// 第二个返回值表示是否在已拉取列表中找到。
func (r *ModelRegistry) ResolveModelID(id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false
	}
	p, err := r.CurrentProvider()
	if err != nil {
		return id, false
	}
	r.mu.RLock()
	list := r.modelsCache[p.Name]
	r.mu.RUnlock()
	for _, m := range list {
		if m.ID == id {
			return m.ID, true
		}
	}
	for _, m := range list {
		if strings.EqualFold(m.ID, id) {
			return m.ID, true
		}
	}
	return id, false
}

// modelIDs 提取模型 ID 列表
func modelIDs(models []ModelInfo) []string {
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

// InvalidateModels 清空当前 provider 的模型列表缓存，下次 /model list 重新拉取。
func (r *ModelRegistry) InvalidateModels() {
	p, err := r.CurrentProvider()
	if err != nil {
		return
	}
	r.mu.Lock()
	delete(r.modelsCache, p.Name)
	r.mu.Unlock()
}

// HasFetched 当前 provider 是否已拉取
func (r *ModelRegistry) HasFetched() bool {
	p, err := r.CurrentProvider()
	if err != nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.modelsCache[p.Name]) > 0
}

// HasProvider 是否已配置至少一个 provider
func (r *ModelRegistry) HasProvider() bool {
	if r.store == nil {
		return false
	}
	d, err := r.store.Load()
	return err == nil && len(d.Providers) > 0
}

// Render 格式化当前 provider 模型列表
func (r *ModelRegistry) Render() string {
	p, err := r.CurrentProvider()
	if err != nil {
		return "尚未配置模型提供商"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("🔌 当前提供商: %s\n", p.Name))
	b.WriteString(fmt.Sprintf("🧠 模型元数据: %s\n", r.catalogSummary()))
	b.WriteString("🤖 可用模型:\n")
	cur := p.Model
	r.mu.RLock()
	list := r.modelsCache[p.Name]
	r.mu.RUnlock()
	if len(list) == 0 {
		b.WriteString("(尚未拉取, 请稍后重试)\n")
		b.WriteString(fmt.Sprintf("当前模型: %s — 上下文 %s\n", cur, r.DescribeWindow(p.Name, cur)))
		return b.String()
	}
	for _, m := range list {
		marker := "  "
		if m.ID == cur {
			marker = "▶"
		}
		info := r.resolveWindowInfo(p.Name, m.ID)
		if info.Source == WindowSourceNone {
			b.WriteString(fmt.Sprintf("%s %s — %s\n", marker, m.ID, formatWindow(info)))
			continue
		}
		b.WriteString(fmt.Sprintf("%s %s — 上下文 %s\n", marker, m.ID, formatWindow(info)))
	}
	if warn := r.outputLimitWarning(p.Name, cur); warn != "" {
		b.WriteString("\n" + warn + "\n")
	}
	b.WriteString("\n使用 /model <ID> 切换模型, /model ctx <ID> <tokens> 手动指定窗口")
	b.WriteString("\n/model list 刷新列表, /models refresh 刷新 models.dev 元数据")
	b.WriteString("\n/provider 管理提供商")
	return b.String()
}

// outputLimitWarning 用目录的 limit.output 校验 ai.max_tokens。
// 目录不可用时返回空串——没有依据就不提示。
func (r *ModelRegistry) outputLimitWarning(providerName, model string) string {
	if r.cfg == nil || r.cfg.MaxTokens <= 0 {
		return ""
	}
	cat, ok := r.catalogModel(providerName, model)
	if !ok || cat.Output <= 0 {
		return ""
	}
	if r.cfg.MaxTokens <= cat.Output {
		return ""
	}
	return fmt.Sprintf("⚠️ ai.max_tokens=%d 超过 %s 的输出上限 %d（models.dev:%s），请下调配置",
		r.cfg.MaxTokens, model, cat.Output, cat.Provider)
}

// RenderProviders 格式化所有提供商
func (r *ModelRegistry) RenderProviders() string {
	if r.store == nil {
		return "尚未配置模型提供商(provider store 未初始化)\n\n添加方法:\n/provider add <名称> <BaseURL> <APIKey>\n示例: /provider add deepseek https://api.deepseek.com/v1 sk-xxx"
	}
	d, err := r.store.Load()
	if err != nil {
		return "读取提供商失败: " + err.Error()
	}
	if len(d.Providers) == 0 {
		return "尚未配置任何模型提供商\n\n添加方法:\n/provider add <名称> <BaseURL> <APIKey>\n示例: /provider add deepseek https://api.deepseek.com/v1 sk-xxx"
	}
	var b strings.Builder
	b.WriteString("🔌 模型提供商:\n")
	for _, p := range d.Providers {
		marker := "  "
		if p.Name == d.Current {
			marker = "▶"
		}
		model := p.Model
		if model == "" {
			model = "(未设置, 用 /model 选择)"
		}
		proxyTxt := ""
		if p.Proxy != "" {
			proxyTxt = " | 代理: " + p.Proxy
		}
		b.WriteString(fmt.Sprintf("%s %s — %s | 模型: %s%s\n", marker, p.Name, p.BaseURL, model, proxyTxt))
	}
	b.WriteString("\n/provider use <名称> 切换\n/provider add <名称> <BaseURL> <APIKey> [代理] 添加\n/provider proxy <名称> <代理URL> 设置代理\n/provider remove <名称> 删除")
	return b.String()
}
