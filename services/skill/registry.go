package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// RegistryConfig 配置云技能仓库（默认 ClawHub 公共 API）。
type RegistryConfig struct {
	BaseURL string
	Proxy   string
	Timeout time.Duration
}

// RegistryClient 访问 ClawHub 公共只读 API：搜索、详情/安全审计、下载。
type RegistryClient struct {
	BaseURL string
	client  *http.Client
}

// RemoteSummary 是云仓库搜索结果的一行。
type RemoteSummary struct {
	Slug        string   `json:"slug"`
	DisplayName string   `json:"display_name"`
	Summary     string   `json:"summary"`
	Owner       string   `json:"owner"`
	Version     string   `json:"version,omitempty"`
	Categories  []string `json:"categories,omitempty"`
	Downloads   int      `json:"downloads,omitempty"`
	Official    bool     `json:"official,omitempty"`
}

// RemoteSkillInfo 是云仓库技能详情与安全审计结论。
type RemoteSkillInfo struct {
	Slug        string
	DisplayName string
	Summary     string
	Owner       string
	Version     string
	SkillURL    string
	Audit       AuditInfo
}

func NewRegistry(cfg RegistryConfig) *RegistryClient {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "https://clawhub.ai"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if p := strings.TrimSpace(cfg.Proxy); p != "" {
		if pu, err := url.Parse(p); err == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	return &RegistryClient{
		BaseURL: base,
		client:  &http.Client{Timeout: cfg.Timeout, Transport: transport},
	}
}

func (c *RegistryClient) get(ctx context.Context, path string, q url.Values) ([]byte, int, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Canmao-Skill/1.0")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return body, resp.StatusCode, fmt.Errorf("云仓库返回 HTTP %d: %s", resp.StatusCode, msg)
	}
	return body, resp.StatusCode, nil
}

// Search 搜索 ClawHub 技能。
func (c *RegistryClient) Search(ctx context.Context, query string, limit int) ([]RemoteSummary, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("搜索词不能为空")
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 20 {
		limit = 20
	}
	q := url.Values{}
	q.Set("q", query)
	q.Set("limit", strconv.Itoa(limit))
	q.Set("nonSuspiciousOnly", "true")
	body, _, err := c.get(ctx, "/api/v1/search", q)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []struct {
			Slug        string   `json:"slug"`
			DisplayName string   `json:"displayName"`
			Summary     string   `json:"summary"`
			OwnerHandle string   `json:"ownerHandle"`
			Version     string   `json:"version"`
			Categories  []string `json:"categories"`
			Downloads   int      `json:"downloads"`
			Official    bool     `json:"official"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析搜索结果: %w", err)
	}
	out := make([]RemoteSummary, 0, len(resp.Results))
	for _, r := range resp.Results {
		out = append(out, RemoteSummary{
			Slug: r.Slug, DisplayName: r.DisplayName, Summary: r.Summary, Owner: r.OwnerHandle,
			Version: r.Version, Categories: r.Categories, Downloads: r.Downloads, Official: r.Official,
		})
	}
	return out, nil
}

// Inspect 获取技能详情并读取 ClawHub 安全审计（verify）结论。
// 审计服务不可用时返回 info（Audit.OK=false），由调用方决定是否允许安装。
func (c *RegistryClient) Inspect(ctx context.Context, slug, owner, version string) (*RemoteSkillInfo, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, fmt.Errorf("技能 slug 不能为空")
	}
	owner = strings.TrimSpace(strings.TrimPrefix(owner, "@"))
	q := url.Values{}
	if owner != "" {
		q.Set("ownerHandle", owner)
	}
	body, _, err := c.get(ctx, "/api/v1/skills/"+url.PathEscape(slug), q)
	if err != nil {
		return nil, err
	}
	var detail struct {
		Skill struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"displayName"`
			Summary     string `json:"summary"`
		} `json:"skill"`
		LatestVersion *struct {
			Version string `json:"version"`
		} `json:"latestVersion"`
		Owner *struct {
			Handle string `json:"handle"`
		} `json:"owner"`
		Moderation *struct {
			IsSuspicious     bool   `json:"isSuspicious"`
			IsMalwareBlocked bool   `json:"isMalwareBlocked"`
			Verdict          string `json:"verdict"`
			Summary          string `json:"summary"`
		} `json:"moderation"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return nil, fmt.Errorf("解析技能详情: %w", err)
	}
	info := &RemoteSkillInfo{
		Slug: slug, DisplayName: detail.Skill.DisplayName, Summary: detail.Skill.Summary,
		Owner: owner, Version: strings.TrimSpace(version),
	}
	if detail.Owner != nil && detail.Owner.Handle != "" {
		info.Owner = detail.Owner.Handle
	}
	if info.Version == "" && detail.LatestVersion != nil {
		info.Version = detail.LatestVersion.Version
	}
	if info.DisplayName == "" {
		info.DisplayName = slug
	}
	if info.Owner != "" {
		info.SkillURL = "https://clawhub.ai/" + info.Owner + "/skills/" + slug
	} else {
		info.SkillURL = "https://clawhub.ai/skills/" + slug
	}
	info.Audit = AuditInfo{Decision: "error", Status: "unavailable", CheckedAt: time.Now().Format(time.RFC3339)}
	moderationBlocked := false
	if detail.Moderation != nil {
		if detail.Moderation.IsMalwareBlocked || detail.Moderation.IsSuspicious {
			moderationBlocked = true
			info.Audit.OK = false
			info.Audit.Decision = "blocked"
			info.Audit.Status = detail.Moderation.Verdict
			if detail.Moderation.Summary != "" {
				info.Audit.Reasons = append(info.Audit.Reasons, detail.Moderation.Summary)
			}
		}
	}
	vq := url.Values{}
	if info.Owner != "" {
		vq.Set("ownerHandle", info.Owner)
	}
	if info.Version != "" {
		vq.Set("version", info.Version)
	}
	vbody, _, verr := c.get(ctx, "/api/v1/skills/"+url.PathEscape(slug)+"/verify", vq)
	if verr != nil {
		info.Audit.OK = false
		if !moderationBlocked {
			info.Audit.Decision = "error"
			info.Audit.Status = "unavailable"
		}
		info.Audit.Reasons = append(info.Audit.Reasons, verr.Error())
		return info, nil
	}
	var verify struct {
		OK        bool     `json:"ok"`
		Decision  string   `json:"decision"`
		Reasons   []string `json:"reasons"`
		Version   string   `json:"version"`
		Publisher string   `json:"publisherHandle"`
		Security  *struct {
			Status  string `json:"status"`
			Passed  bool   `json:"passed"`
			Summary string `json:"summary"`
		} `json:"security"`
	}
	if err := json.Unmarshal(vbody, &verify); err != nil {
		info.Audit.OK = false
		info.Audit.Decision = "error"
		info.Audit.Status = "unavailable"
		info.Audit.Reasons = append(info.Audit.Reasons, "解析安全审计结果失败: "+err.Error())
		return info, nil
	}
	if verify.Version != "" {
		info.Version = verify.Version
	}
	if verify.Publisher != "" {
		info.Owner = verify.Publisher
		info.SkillURL = "https://clawhub.ai/" + info.Owner + "/skills/" + slug
	}
	info.Audit.OK = verify.OK && strings.EqualFold(verify.Decision, "pass") && !moderationBlocked
	info.Audit.Decision = verify.Decision
	info.Audit.Reasons = append(info.Audit.Reasons, verify.Reasons...)
	if moderationBlocked {
		info.Audit.OK = false
		info.Audit.Decision = "blocked"
	}
	if verify.Security != nil {
		if !moderationBlocked {
			info.Audit.Status = verify.Security.Status
		}
		info.Audit.Summary = verify.Security.Summary
		if !verify.Security.Passed && !strings.EqualFold(verify.Security.Status, "clean") {
			info.Audit.OK = false
		}
		switch strings.ToLower(verify.Security.Status) {
		case "malicious", "suspicious", "error", "failed":
			info.Audit.OK = false
		}
	}
	if info.Audit.Decision == "" {
		info.Audit.Decision = "unknown"
	}
	info.Audit.AuditURL = info.SkillURL + "/security-audit"
	if info.Version != "" {
		info.Audit.AuditURL += "?version=" + url.QueryEscape(info.Version)
	}
	return info, nil
}

// Download 下载指定版本的技能 ZIP。仅支持托管 ZIP；GitHub 源码交接明确拒绝。
func (c *RegistryClient) Download(ctx context.Context, slug, owner, version string) ([]byte, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, fmt.Errorf("技能 slug 不能为空")
	}
	q := url.Values{}
	q.Set("slug", slug)
	if owner = strings.TrimSpace(strings.TrimPrefix(owner, "@")); owner != "" {
		q.Set("ownerHandle", owner)
	}
	if version = strings.TrimSpace(version); version != "" {
		q.Set("version", version)
	}
	u := c.BaseURL + "/api/v1/download?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Canmao-Skill/1.0")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("下载技能失败 HTTP %d: %s", resp.StatusCode, msg)
	}
	if len(body) >= 2 && body[0] == 'P' && body[1] == 'K' {
		return body, nil
	}
	text := strings.TrimSpace(string(body))
	if strings.Contains(text, "public-github") {
		return nil, fmt.Errorf("该版本未托管 ZIP，而是 GitHub 源码交接，暂不支持自动安装")
	}
	if len(text) > 200 {
		text = text[:200]
	}
	return nil, fmt.Errorf("云仓库返回的不是 ZIP 技能包: %s", text)
}
