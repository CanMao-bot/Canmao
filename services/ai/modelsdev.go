package ai

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/store/modelsdev"
)

// catalogCache 保存 models.dev 目录的内存索引与最近一次拉取状态。
// 目录缺失/拉取失败都不影响解析：resolveWindowInfo 会继续降级。
type catalogCache struct {
	mu       sync.RWMutex
	cat      *modelsdev.Catalog
	lastErr  string
	lastOK   time.Time
	fetching bool
	opts     catalogOptions
}

type catalogOptions struct {
	enabled bool
	dir     string
	url     string
	proxy   string
	timeout time.Duration
	refresh time.Duration
}

func catalogOptionsFrom(cfg core.ModelsDevConfig, dataDir string) catalogOptions {
	dir := strings.TrimSpace(cfg.Dir)
	if dir == "" {
		dir = filepath.Join(dataDir, "modelsdev")
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	refresh := time.Duration(cfg.RefreshHours) * time.Hour
	if refresh <= 0 {
		refresh = 24 * time.Hour
	}
	url := strings.TrimSpace(cfg.URL)
	if url == "" {
		url = modelsdev.DefaultURL
	}
	return catalogOptions{
		enabled: cfg.Enabled == nil || *cfg.Enabled,
		dir:     dir,
		url:     url,
		proxy:   strings.TrimSpace(cfg.Proxy),
		timeout: timeout,
		refresh: refresh,
	}
}

// SetCatalog 直接注入目录(测试/离线导入)。
func (r *ModelRegistry) SetCatalog(c *modelsdev.Catalog) {
	if r.catalog == nil {
		r.catalog = &catalogCache{}
	}
	r.catalog.mu.Lock()
	r.catalog.cat = c
	r.catalog.mu.Unlock()
}

// StartCatalog 启动后台目录加载与定时刷新。
//
// 🔴 绝不阻塞启动：所有磁盘与网络 IO 都在这个 goroutine 里，调用方立即返回。
// 首次拉取的失败只打 WARN，解析继续用内置表与 ai.default_context_window。
func (r *ModelRegistry) StartCatalog(ctx context.Context, cfg core.ModelsDevConfig, dataDir string) {
	if r.catalog == nil {
		r.catalog = &catalogCache{}
	}
	opts := catalogOptionsFrom(cfg, dataDir)
	r.catalog.mu.Lock()
	r.catalog.opts = opts
	r.catalog.mu.Unlock()
	go r.runCatalog(ctx, opts)
}

func (r *ModelRegistry) runCatalog(ctx context.Context, opts catalogOptions) {
	// 先读上一次缓存：断网时这份数据仍然可用。
	if c, err := modelsdev.Load(opts.dir); err == nil {
		r.adoptCatalog(c)
		log.Printf("[ai] modelsdev cache_loaded fetched_at=%s providers=%d models=%d",
			c.FetchedAt.Format("2006-01-02"), c.ProviderCount(), c.ModelCount())
	} else if !isNotExist(err) {
		log.Printf("[ai] modelsdev cache_load_failed err=%v", err)
	}

	if !opts.enabled {
		log.Printf("[ai] modelsdev disabled: 使用内置表与默认值")
		return
	}
	if r.catalogStale(opts.refresh) {
		if err := r.fetchCatalog(ctx, opts); err != nil {
			log.Printf("[ai] modelsdev fetch_failed err=%v keep_cache=%t", err, r.hasCatalog())
		}
	}
	ticker := time.NewTicker(opts.refresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.fetchCatalog(ctx, opts); err != nil {
				log.Printf("[ai] modelsdev fetch_failed err=%v keep_cache=%t", err, r.hasCatalog())
			}
		}
	}
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

func (r *ModelRegistry) catalogStale(refresh time.Duration) bool {
	r.catalog.mu.RLock()
	defer r.catalog.mu.RUnlock()
	if r.catalog.cat == nil {
		return true
	}
	return time.Since(r.catalog.cat.FetchedAt) >= refresh
}

func (r *ModelRegistry) hasCatalog() bool {
	r.catalog.mu.RLock()
	defer r.catalog.mu.RUnlock()
	return r.catalog.cat != nil
}

func (r *ModelRegistry) adoptCatalog(c *modelsdev.Catalog) {
	r.catalog.mu.Lock()
	r.catalog.cat = c
	r.catalog.lastOK = time.Now()
	r.catalog.lastErr = ""
	r.catalog.mu.Unlock()
}

// RefreshCatalog 手动刷新(/models refresh)。保留旧缓存的策略与后台一致。
func (r *ModelRegistry) RefreshCatalog(ctx context.Context) error {
	if r.catalog == nil {
		r.catalog = &catalogCache{}
	}
	r.catalog.mu.RLock()
	opts := r.catalog.opts
	r.catalog.mu.RUnlock()
	if opts.dir == "" {
		opts = catalogOptionsFrom(core.ModelsDevConfig{}, "data")
	}
	if !opts.enabled {
		return fmt.Errorf("models.dev 已在配置中关闭(ai.models_dev.enabled=false)")
	}
	return r.fetchCatalog(ctx, opts)
}

func (r *ModelRegistry) fetchCatalog(ctx context.Context, opts catalogOptions) error {
	r.catalog.mu.Lock()
	if r.catalog.fetching {
		r.catalog.mu.Unlock()
		return fmt.Errorf("models.dev 正在刷新，请稍后")
	}
	r.catalog.fetching = true
	r.catalog.mu.Unlock()
	defer func() {
		r.catalog.mu.Lock()
		r.catalog.fetching = false
		r.catalog.mu.Unlock()
	}()

	started := time.Now()
	// 代理优先级：显式 ai.models_dev.proxy → 当前 provider 的 Proxy → 直连。
	// 🔴 永远不读 HTTP_PROXY/HTTPS_PROXY：本机那两个变量指向已失效端口。
	proxy := opts.proxy
	if proxy == "" {
		if p, err := r.CurrentProvider(); err == nil {
			proxy = strings.TrimSpace(p.Proxy)
		}
	}
	cat, err := modelsdev.Fetch(ctx, modelsdev.FetchOptions{URL: opts.url, Proxy: proxy, Timeout: opts.timeout})
	if err != nil {
		r.catalog.mu.Lock()
		r.catalog.lastErr = err.Error()
		r.catalog.mu.Unlock()
		return err
	}
	if err := modelsdev.Save(opts.dir, cat); err != nil {
		// 落盘失败不影响本次运行：内存索引仍然有效。
		log.Printf("[ai] modelsdev cache_save_failed err=%v", err)
	}
	r.adoptCatalog(cat)
	log.Printf("[ai] modelsdev fetched providers=%d models=%d elapsed_ms=%d dir=%s",
		cat.ProviderCount(), cat.ModelCount(), time.Since(started).Milliseconds(), opts.dir)
	return nil
}

// catalogSummary 是列表头部的一行状态，便于真机确认数据来源。
func (r *ModelRegistry) catalogSummary() string {
	if r.catalog == nil {
		return "models.dev 未加载（使用内置表 / 默认值）"
	}
	r.catalog.mu.RLock()
	cat, lastErr := r.catalog.cat, r.catalog.lastErr
	r.catalog.mu.RUnlock()
	if cat == nil {
		if lastErr != "" {
			return "models.dev 不可用（使用内置表 / 默认值）"
		}
		return "models.dev 未加载（使用内置表 / 默认值）"
	}
	s := fmt.Sprintf("models.dev@%s（%d providers / %d 模型）", cat.FetchedAt.Format("2006-01-02"), cat.ProviderCount(), cat.ModelCount())
	if lastErr != "" {
		s += "；最近一次刷新失败，沿用该缓存"
	}
	return s
}

// catalogProviderAliases 是本地 provider 名到 models.dev key 的默认映射。
// 配置 ai.models_dev.providers 可覆盖/补充。
var catalogProviderAliases = map[string]string{
	"token-plan":    "alibaba-token-plan",
	"token-plan-cn": "alibaba-token-plan-cn",
	"qwen":          "alibaba",
	"dashscope":     "alibaba",
	"moonshot":      "moonshotai",
	"kimi":          "moonshotai",
	"zhipu":         "z-ai",
	"glm":           "z-ai",
	"gemini":        "google",
}

func (r *ModelRegistry) catalogProviderKey(local string) string {
	name := strings.TrimSpace(local)
	if r.cfg != nil && len(r.cfg.ModelsDev.Providers) > 0 {
		for k, v := range r.cfg.ModelsDev.Providers {
			if strings.EqualFold(strings.TrimSpace(k), name) {
				return strings.TrimSpace(v)
			}
		}
	}
	if r.catalog == nil {
		return ""
	}
	r.catalog.mu.RLock()
	cat := r.catalog.cat
	r.catalog.mu.RUnlock()
	if cat != nil && cat.HasProvider(name) {
		return name
	}
	if mapped, ok := catalogProviderAliases[strings.ToLower(name)]; ok {
		return mapped
	}
	return ""
}

// catalogModel 按 §1.5 的匹配规则在目录里找模型：
//  1. provider 名映射后精确匹配；
//  2. 全局精确匹配(同名多 provider 取较小窗口)；
//  3. 去掉 vendor/ 前缀后重复 1–2。
func (r *ModelRegistry) catalogModel(providerName, model string) (modelsdev.Model, bool) {
	if r.catalog == nil {
		return modelsdev.Model{}, false
	}
	r.catalog.mu.RLock()
	cat := r.catalog.cat
	r.catalog.mu.RUnlock()
	if cat == nil {
		return modelsdev.Model{}, false
	}
	id := strings.TrimSpace(model)
	if id == "" {
		return modelsdev.Model{}, false
	}
	key := r.catalogProviderKey(providerName)
	if m, ok := lookupInProvider(cat, key, id); ok {
		return m, true
	}
	if m, ok := pickSmaller(cat.Find(id)); ok {
		return m, true
	}
	if vendor, rest, ok := strings.Cut(id, "/"); ok && vendor != "" && rest != "" {
		if m, ok := lookupInProvider(cat, key, rest); ok {
			return m, true
		}
		if m, ok := pickSmaller(cat.Find(rest)); ok {
			return m, true
		}
	}
	return modelsdev.Model{}, false
}

func lookupInProvider(cat *modelsdev.Catalog, key, id string) (modelsdev.Model, bool) {
	if key == "" {
		return modelsdev.Model{}, false
	}
	if m, ok := cat.Get(key, id); ok {
		m.Provider = key
		return m, true
	}
	if _, rest, ok := strings.Cut(id, "/"); ok && rest != "" {
		if m, ok := cat.Get(key, rest); ok {
			m.Provider = key
			return m, true
		}
	}
	return modelsdev.Model{}, false
}

// pickSmaller 在同一模型 id 命中多个 provider 时取较小窗口(保守)。
func pickSmaller(models []modelsdev.Model) (modelsdev.Model, bool) {
	var best modelsdev.Model
	found := false
	for _, m := range models {
		if m.Context <= 0 {
			continue
		}
		if !found || m.Context < best.Context {
			best, found = m, true
		}
	}
	return best, found
}

// PriceForModel 返回可用于成本估算的公开牌价(USD / 1M token)。
//
// 只有同一模型 id 在所有 provider 下牌价一致时才返回 —— 用聚合表做金额
// 估算时没有 provider 维度，价格不一致就必须放弃而不是挑一个看起来顺眼的。
func (r *ModelRegistry) PriceForModel(model string) (modelsdev.Price, bool) {
	if r.catalog == nil {
		return modelsdev.Price{}, false
	}
	r.catalog.mu.RLock()
	cat := r.catalog.cat
	r.catalog.mu.RUnlock()
	if cat == nil {
		return modelsdev.Price{}, false
	}
	id := strings.TrimSpace(model)
	if id == "" {
		return modelsdev.Price{}, false
	}
	entries := cat.Find(id)
	if len(entries) == 0 {
		if _, rest, ok := strings.Cut(id, "/"); ok && rest != "" {
			entries = cat.Find(rest)
		}
	}
	var chosen modelsdev.Price
	found := false
	for _, m := range entries {
		if !m.Price.Known {
			// 任一 provider 缺价就无法确认这份聚合对应哪张价目表。
			return modelsdev.Price{}, false
		}
		if !found {
			chosen, found = m.Price, true
			continue
		}
		if !samePrice(chosen, m.Price) {
			return modelsdev.Price{}, false
		}
	}
	return chosen, found
}

func samePrice(a, b modelsdev.Price) bool {
	const eps = 1e-9
	diff := func(x, y float64) bool {
		d := x - y
		return d < eps && d > -eps
	}
	return diff(a.Input, b.Input) && diff(a.Output, b.Output) &&
		diff(a.CacheRead, b.CacheRead) && diff(a.CacheWrite, b.CacheWrite)
}
