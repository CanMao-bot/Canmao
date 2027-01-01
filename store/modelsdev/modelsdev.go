// Package modelsdev 读取 https://models.dev/api.json 的模型元数据。
//
// 这份载荷约 6.9 MB、330 个 provider、1 万条模型；只在启动后台和显式刷新时
// 拉取，解析后落盘为精简索引。解析不依赖网络，也不依赖 HTTP_PROXY/HTTPS_PROXY
// 环境变量：代理只能由配置显式给出，空值即直连。
package modelsdev

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	// DefaultURL 是目录地址；配置可覆盖(镜像/内网缓存)。
	DefaultURL = "https://models.dev/api.json"
	// SchemaVersion 是落盘格式版本。
	SchemaVersion = 1
	// MaxBodyBytes 防止异常响应把内存吃满(真实载荷 ~7 MB)。
	MaxBodyBytes = 64 << 20
)

// Price 是 models.dev 的公开牌价(每 1M token，单位由上游定义)。
// 只解析能确认的数值字段；tiers/context_over_200k 等结构不猜测。
type Price struct {
	Input      float64 `json:"input,omitempty"`
	Output     float64 `json:"output,omitempty"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
	Known      bool    `json:"known"`
}

// Model 是一个 provider 下的单条模型元数据。
type Model struct {
	ID               string   `json:"id"`
	Provider         string   `json:"provider"`
	Context          int      `json:"context,omitempty"`
	Output           int      `json:"output,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
	ToolCall         bool     `json:"tool_call,omitempty"`
	Reasoning        bool     `json:"reasoning,omitempty"`
	Price            Price    `json:"price,omitempty"`
}

// Conversational 判断模型是否可用于文本对话。
// 缺少 modalities 时不武断判否(上游字段缺失 ≠ 非对话模型)。
func (m Model) Conversational() bool {
	if len(m.OutputModalities) == 0 {
		return true
	}
	for _, o := range m.OutputModalities {
		if o == "text" {
			return true
		}
	}
	return false
}

// Catalog 是解析后的内存索引。
type Catalog struct {
	FetchedAt time.Time
	SourceURL string
	Providers map[string]map[string]Model // provider key → model id → model
}

// ProviderCount 返回 provider 数量。
func (c *Catalog) ProviderCount() int {
	if c == nil {
		return 0
	}
	return len(c.Providers)
}

// ModelCount 返回模型条数(同一 id 在不同 provider 下分别计数)。
func (c *Catalog) ModelCount() int {
	if c == nil {
		return 0
	}
	n := 0
	for _, models := range c.Providers {
		n += len(models)
	}
	return n
}

// Get 按 provider key 和模型 id 精确查找。
func (c *Catalog) Get(provider, model string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	models, ok := c.Providers[provider]
	if !ok {
		return Model{}, false
	}
	m, ok := models[model]
	return m, ok
}

// HasProvider 判断目录里是否有该 provider key。
func (c *Catalog) HasProvider(provider string) bool {
	if c == nil {
		return false
	}
	_, ok := c.Providers[provider]
	return ok
}

// Find 返回所有 provider 下 id 精确等于 model 的条目，按 provider 名排序。
func (c *Catalog) Find(model string) []Model {
	if c == nil {
		return nil
	}
	out := make([]Model, 0, 4)
	for key, models := range c.Providers {
		if m, ok := models[model]; ok {
			m.Provider = key
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

type rawProvider struct {
	Models map[string]rawModel `json:"models"`
}

type rawModel struct {
	ID         string `json:"id"`
	ToolCall   bool   `json:"tool_call"`
	Reasoning  bool   `json:"reasoning"`
	Modalities struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Cost map[string]json.RawMessage `json:"cost"`
}

func number(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	return f, true
}

// Parse 把 api.json 解析为目录；fetchedAt 记录这次拉取时间。
func Parse(body []byte, sourceURL string, fetchedAt time.Time) (*Catalog, error) {
	var raw map[string]rawProvider
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析 models.dev 载荷: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("models.dev 载荷为空")
	}
	c := &Catalog{FetchedAt: fetchedAt, SourceURL: sourceURL, Providers: make(map[string]map[string]Model, len(raw))}
	for key, p := range raw {
		models := make(map[string]Model, len(p.Models))
		for id, rm := range p.Models {
			if rm.ID == "" {
				rm.ID = id
			}
			m := Model{
				ID:               rm.ID,
				Provider:         key,
				Context:          rm.Limit.Context,
				Output:           rm.Limit.Output,
				InputModalities:  rm.Modalities.Input,
				OutputModalities: rm.Modalities.Output,
				ToolCall:         rm.ToolCall,
				Reasoning:        rm.Reasoning,
			}
			in, inOK := number(rm.Cost["input"])
			out, outOK := number(rm.Cost["output"])
			cacheRead, cacheReadOK := number(rm.Cost["cache_read"])
			cacheWrite, cacheWriteOK := number(rm.Cost["cache_write"])
			if inOK || outOK || cacheReadOK || cacheWriteOK {
				m.Price = Price{Input: in, Output: out, CacheRead: cacheRead, CacheWrite: cacheWrite, Known: inOK && outOK}
			}
			if m.Context < 0 {
				m.Context = 0
			}
			models[id] = m
		}
		c.Providers[key] = models
	}
	return c, nil
}

// ---- 落盘 ----

type diskFile struct {
	Version   int                         `json:"version"`
	FetchedAt int64                       `json:"fetched_at"`
	SourceURL string                      `json:"source_url"`
	Providers map[string]map[string]Model `json:"providers"`
}

// Save 原子写入精简索引，避免把 6.9 MB 原始载荷原样留在磁盘上。
func Save(dir string, c *Catalog) error {
	if c == nil {
		return fmt.Errorf("catalog 为空")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f := diskFile{Version: SchemaVersion, FetchedAt: c.FetchedAt.Unix(), SourceURL: c.SourceURL, Providers: c.Providers}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".catalog-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(dir, "catalog.json"))
}

// Load 读取落盘索引；文件缺失返回 os.ErrNotExist。
func Load(dir string) (*Catalog, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return nil, err
	}
	var f diskFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析 catalog 缓存: %w", err)
	}
	if f.Version != SchemaVersion {
		return nil, fmt.Errorf("catalog 缓存版本 %d 不受支持", f.Version)
	}
	return &Catalog{FetchedAt: time.Unix(f.FetchedAt, 0), SourceURL: f.SourceURL, Providers: f.Providers}, nil
}

// ---- 拉取 ----

// FetchOptions 显式描述网络参数。Proxy 为空表示直连。
type FetchOptions struct {
	URL     string
	Proxy   string
	Timeout time.Duration
}

// Fetch 拉取并解析目录。
//
// 🔴 代理只来自 Proxy 字段：这里刻意不使用 http.ProxyFromEnvironment，
// 以免继承已失效的 HTTP_PROXY/HTTPS_PROXY 把拉取卡死(B21 实测踩过)。
func Fetch(ctx context.Context, opt FetchOptions) (*Catalog, error) {
	urlStr := opt.URL
	if urlStr == "" {
		urlStr = DefaultURL
	}
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	tr := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if opt.Proxy != "" {
		u, err := url.Parse(opt.Proxy)
		if err != nil {
			return nil, fmt.Errorf("models.dev 代理无效: %w", err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{Timeout: timeout, Transport: tr}
	defer client.CloseIdleConnections()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取 models.dev: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("拉取 models.dev: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("读取 models.dev: %w", err)
	}
	return Parse(body, urlStr, time.Now())
}
