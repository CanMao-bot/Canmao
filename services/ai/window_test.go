package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/modelsdev"
	"gobot/store/modelwin"
	"gobot/store/provider"
)

// windowFixture 构造一个带 provider store 与已拉取列表的注册表。
func windowFixture(t *testing.T, models ...ModelInfo) (*ModelRegistry, *core.AIConfig) {
	t.Helper()
	dir := t.TempDir()
	st, err := provider.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(&provider.Data{Current: "token-plan", Providers: []provider.Provider{{
		Name: "token-plan", BaseURL: "https://example.invalid/v1", APIKey: "k", Model: "qwen3.8-flash",
	}}}); err != nil {
		t.Fatal(err)
	}
	cfg := &core.AIConfig{
		MaxTokens:            16384,
		DefaultContextWindow: 1048576,
		ModelsDev:            core.ModelsDevConfig{Providers: map[string]string{"token-plan": "alibaba-token-plan"}},
	}
	r := NewModelRegistry(cfg)
	r.SetStore(st)
	r.mu.Lock()
	r.modelsCache["token-plan"] = models
	r.mu.Unlock()
	return r, cfg
}

// catalogFixture 用真实目录片段构造 Catalog。
func catalogFixture(t *testing.T, providers map[string]map[string]modelsdev.Model) *modelsdev.Catalog {
	t.Helper()
	return &modelsdev.Catalog{FetchedAt: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), SourceURL: "fixture", Providers: providers}
}

func catModel(providerID, id string, ctxWin, out int) modelsdev.Model {
	return modelsdev.Model{
		ID: id, Provider: providerID, Context: ctxWin, Output: out,
		InputModalities: []string{"text"}, OutputModalities: []string{"text"},
	}
}

func TestRenderUnlistedModelUsesDefaultNot64000(t *testing.T) {
	r, _ := windowFixture(t, ModelInfo{ID: "qwen5-experimental"})
	out := r.Render()
	if !strings.Contains(out, "1048576（默认）") {
		t.Fatalf("未收录模型应显示默认值: %s", out)
	}
	if strings.Contains(out, "64000") {
		t.Fatalf("仍出现 64000: %s", out)
	}
	if win, src := r.ResolveWindow("token-plan", "qwen5-experimental"); win != 1048576 || src != WindowSourceDefault {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
}

func TestRenderShowsEverySource(t *testing.T) {
	r, _ := windowFixture(t,
		ModelInfo{ID: "api-model", ContextWindow: 777777},
		ModelInfo{ID: "catalog-model"},
		ModelInfo{ID: "gpt-4o"},
		ModelInfo{ID: "manual-model"},
		ModelInfo{ID: "mystery-model"},
	)
	if err := r.SetManualWindow("manual-model", 4242); err != nil {
		t.Fatal(err)
	}
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"alibaba-token-plan": {"catalog-model": catModel("alibaba-token-plan", "catalog-model", 555555, 65536)},
	}))
	out := r.Render()
	for _, want := range []string{
		"api-model — 上下文 777777（provider）",
		"catalog-model — 上下文 555555（models.dev:alibaba-token-plan）",
		"gpt-4o — 上下文 128000（内置表）",
		"manual-model — 上下文 4242（手动）",
		"mystery-model — 上下文 1048576（默认）",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少 %q:\n%s", want, out)
		}
	}
}

// 回归缺陷 3：列表显示与运行时必须是同一解析结果。
func TestDisplayAndRuntimeAgree(t *testing.T) {
	r, _ := windowFixture(t,
		ModelInfo{ID: "api-model", ContextWindow: 777777},
		ModelInfo{ID: "qwen3.8-flash"},
		ModelInfo{ID: "unknown-x"},
	)
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"alibaba-token-plan": {"qwen3.8-flash": catModel("alibaba-token-plan", "qwen3.8-flash", 1000000, 131072)},
	}))
	if err := r.SetManualWindow("unknown-x", 12345); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api-model", "qwen3.8-flash", "unknown-x"} {
		info := r.resolveWindowInfo("token-plan", id)
		win, src := r.ResolveWindow("token-plan", id)
		if win != info.Window || src != info.Source {
			t.Fatalf("%s: ResolveWindow=%d/%s info=%d/%s", id, win, src, info.Window, info.Source)
		}
		if runtime := r.ContextWindowFor(id); runtime != win {
			t.Fatalf("%s: 运行时=%d 显示=%d", id, runtime, win)
		}
		if shown := r.DescribeWindow("token-plan", id); shown != formatWindow(info) {
			t.Fatalf("%s: DescribeWindow=%q formatWindow=%q", id, shown, formatWindow(info))
		}
		if !strings.Contains(r.Render(), formatWindow(info)) {
			t.Fatalf("%s: Render 与解析结果不一致", id)
		}
	}
}

func TestProviderOverrideWinsBothPaths(t *testing.T) {
	r, _ := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"alibaba-token-plan": {"qwen3.8-flash": catModel("alibaba-token-plan", "qwen3.8-flash", 1000000, 131072)},
	}))
	r.SetContextWindow("token-plan", 900000)
	if win, src := r.ResolveWindow("token-plan", "qwen3.8-flash"); win != 900000 || src != WindowSourceProvider {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
	if got := r.ContextWindowFor("qwen3.8-flash"); got != 900000 {
		t.Fatalf("ContextWindowFor = %d", got)
	}
	if out := r.Render(); !strings.Contains(out, "900000（provider）") {
		t.Fatalf("Render 未使用 provider 覆盖: %s", out)
	}
}

func TestCatalogSameModelSmallerWins(t *testing.T) {
	r, _ := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"crossmodel": {"qwen3.8-flash": catModel("crossmodel", "qwen3.8-flash", 1000000, 131072)},
		"liquid":     {"qwen3.8-flash": catModel("liquid", "qwen3.8-flash", 1048576, 131072)},
	}))
	// provider 名 token-plan 还没映射到任何目录 key 时走全局查找。
	win, src := r.ResolveWindow("unmapped-provider", "qwen3.8-flash")
	if win != 1000000 || src != WindowSourceCatalog {
		t.Fatalf("ResolveWindow = %d/%s, want 1000000/models.dev", win, src)
	}
	info := r.resolveWindowInfo("unmapped-provider", "qwen3.8-flash")
	if info.Detail != "crossmodel" {
		t.Fatalf("来源 provider = %q, want crossmodel", info.Detail)
	}
	if out := r.DescribeWindow("token-plan", "qwen3.8-flash"); !strings.Contains(out, "1000000") {
		t.Fatalf("DescribeWindow = %q", out)
	}
}

func TestBuiltinPrefixAndNonChat(t *testing.T) {
	r, _ := windowFixture(t,
		ModelInfo{ID: "qwen3.8-flash-2026-preview"},
		ModelInfo{ID: "totally-unknown"},
		ModelInfo{ID: "wan2.7-image-extra"},
	)
	if win, src := r.ResolveWindow("token-plan", "qwen3.8-flash-2026-preview"); win != 1000000 || src != WindowSourceBuiltin {
		t.Fatalf("前缀匹配 = %d/%s", win, src)
	}
	if win, src := r.ResolveWindow("token-plan", "totally-unknown"); win != 1048576 || src != WindowSourceDefault {
		t.Fatalf("未命中前缀 = %d/%s", win, src)
	}
	if win, src := r.ResolveWindow("token-plan", "wan2.7-image-extra"); win != 0 || src != WindowSourceNone {
		t.Fatalf("非对话模型 = %d/%s", win, src)
	}
	out := r.Render()
	if !strings.Contains(out, "wan2.7-image-extra — 非对话模型") {
		t.Fatalf("非对话模型标注缺失: %s", out)
	}
	// gpt-4 不能前缀命中 gpt-4o（分隔符约束）。
	if _, ok := builtinWindow("gpt-4office"); ok {
		t.Fatal("gpt-4 不应前缀匹配 gpt-4office")
	}
}

func TestCatalogModalitiesMarkNonChat(t *testing.T) {
	r, _ := windowFixture(t, ModelInfo{ID: "qwen-image-3"})
	m := catModel("alibaba", "qwen-image-3", 4096, 4096)
	m.OutputModalities = []string{"image"}
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"alibaba": {"qwen-image-3": m},
	}))
	if win, src := r.ResolveWindow("token-plan", "qwen-image-3"); win != 0 || src != WindowSourceNone {
		t.Fatalf("目录判定非对话 = %d/%s", win, src)
	}
}

func TestManualWindowPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := modelwin.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, cfg := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	r.SetWindowStore(store)
	if err := r.SetManualWindow("qwen3.8-flash", 4242); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Render(), "4242（手动）") {
		t.Fatalf("Render: %s", r.Render())
	}
	// 模拟重启：新注册表从同一文件加载。
	r2 := NewModelRegistry(cfg)
	r2.SetStore(r.store)
	r2.SetWindowStore(store)
	r2.mu.Lock()
	r2.modelsCache["token-plan"] = []ModelInfo{{ID: "qwen3.8-flash"}}
	r2.mu.Unlock()
	if win, src := r2.ResolveWindow("token-plan", "qwen3.8-flash"); win != 4242 || src != WindowSourceManual {
		t.Fatalf("重启后 = %d/%s", win, src)
	}
}

func TestDefaultContextWindowIsConfigurable(t *testing.T) {
	r, cfg := windowFixture(t, ModelInfo{ID: "unlisted"})
	cfg.DefaultContextWindow = 32768
	if win, src := r.ResolveWindow("token-plan", "unlisted"); win != 32768 || src != WindowSourceDefault {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
	if got := r.ContextWindowFor("unlisted"); got != 32768 {
		t.Fatalf("ContextWindowFor = %d", got)
	}
	if !strings.Contains(r.Render(), "32768（默认）") {
		t.Fatalf("Render: %s", r.Render())
	}
}

// FetchFor 不许再把未收录模型填成默认值：列表里必须保持“未解释”状态。
func TestFetchForLeavesUnknownWindowUnowned(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewEncoder(w).Encode(map[string]interface{}{
			"data": []map[string]string{{"id": "brand-new-model"}},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r, _ := windowFixture(t)
	list, err := r.FetchFor(context.Background(), &provider.Provider{Name: "token-plan", BaseURL: server.URL, APIKey: "k", Model: "brand-new-model"})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ContextWindow != 0 {
		t.Fatalf("FetchFor 不应回填窗口: %+v", list)
	}
	if win, src := r.ResolveWindow("token-plan", "brand-new-model"); win != 1048576 || src != WindowSourceDefault {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
}

// 目录不可用(超时/缺失)时：解析仍工作、不 panic、不阻塞启动。
func TestCatalogTimeoutDegradesResolution(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer slow.Close()
	defer close(release)

	r, _ := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	// 直接配置拉取参数，避免后台定时器干扰；超时 100ms 是行为断言，不依赖墙钟。
	r.catalog.mu.Lock()
	r.catalog.opts = catalogOptions{
		enabled: true, dir: t.TempDir(), url: slow.URL,
		timeout: 100 * time.Millisecond, refresh: 24 * time.Hour,
	}
	r.catalog.mu.Unlock()
	if err := r.RefreshCatalog(context.Background()); err == nil {
		t.Fatal("超时的目录拉取应报错")
	}
	if win, src := r.ResolveWindow("token-plan", "qwen3.8-flash"); win != 1000000 || src != WindowSourceBuiltin {
		t.Fatalf("失败后解析被破坏: %d/%s", win, src)
	}
}

// 启动路径绝不能在后台拉取返回前被卡住：拉取还挂在服务端时，
// StartCatalog 必须已返回。
func TestCatalogStartDoesNotWaitForFetch(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(requested) })
		<-release
	}))
	defer slow.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := core.ModelsDevConfig{Enabled: boolPtr(true), URL: slow.URL, TimeoutSeconds: 30, RefreshHours: 24}
	r, _ := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	done := make(chan struct{})
	go func() {
		r.StartCatalog(ctx, cfg, t.TempDir())
		close(done)
	}()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("后台拉取没有启动")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartCatalog 在拉取完成前没有返回")
	}
	// 启动后解析立刻可用，不等待目录。
	if win, src := r.ResolveWindow("token-plan", "qwen3.8-flash"); win != 1000000 || src != WindowSourceBuiltin {
		t.Fatalf("目录未就绪时应退回内置表: %d/%s", win, src)
	}
}

// 刷新失败必须保留上一次成功缓存，而不是把解析打回默认值。
func TestRefreshFailureKeepsPreviousCatalog(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer bad.Close()

	r, _ := windowFixture(t, ModelInfo{ID: "qwen3.8-flash"})
	r.SetCatalog(catalogFixture(t, map[string]map[string]modelsdev.Model{
		"alibaba-token-plan": {"qwen3.8-flash": catModel("alibaba-token-plan", "qwen3.8-flash", 777777, 131072)},
	}))
	r.catalog.mu.Lock()
	r.catalog.opts = catalogOptions{
		enabled: true, dir: t.TempDir(), url: bad.URL,
		timeout: time.Second, refresh: 24 * time.Hour,
	}
	r.catalog.mu.Unlock()
	if err := r.RefreshCatalog(context.Background()); err == nil {
		t.Fatal("502 应报错")
	}
	if win, src := r.ResolveWindow("token-plan", "qwen3.8-flash"); win != 777777 || src != WindowSourceCatalog {
		t.Fatalf("失败后丢了旧缓存: %d/%s", win, src)
	}
	if !strings.Contains(r.catalogSummary(), "最近一次刷新失败") {
		t.Fatalf("状态行未标注刷新失败: %s", r.catalogSummary())
	}
}

func boolPtr(v bool) *bool { return &v }
