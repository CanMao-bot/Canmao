package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// SourceInfo 记录云仓库来源，供 update/审计追溯。
type SourceInfo struct {
	Registry string `json:"registry"`
	Slug     string `json:"slug"`
	Owner    string `json:"owner,omitempty"`
	Version  string `json:"version"`
}

// AuditInfo 记录 ClawHub 安全审计结论。
type AuditInfo struct {
	OK        bool     `json:"ok"`
	Decision  string   `json:"decision"`
	Status    string   `json:"status,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	Reasons   []string `json:"reasons,omitempty"`
	AuditURL  string   `json:"audit_url,omitempty"`
	CheckedAt string   `json:"checked_at,omitempty"`
}

// Meta 存在技能目录 .canmao/meta.json，描述来源、版本与最近审计。
type Meta struct {
	Origin    string      `json:"origin"`
	Version   int         `json:"version"`
	UpdatedAt string      `json:"updated_at"`
	Source    *SourceInfo `json:"source,omitempty"`
	Audit     *AuditInfo  `json:"audit,omitempty"`
	Findings  []Finding   `json:"findings,omitempty"`
}

// VersionInfo 是技能历史版本列表的一行。
type VersionInfo struct {
	Version   int    `json:"version"`
	Current   bool   `json:"current"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

const maxSkillContentBytes = 64 * 1024

var skillSlugRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// Manager 管理随程序提供的 bundled 技能与可写的 learned/cloud 技能。
// learned 同名技能覆盖 bundled；所有写入都保留旧版本以便回滚。
type Manager struct {
	mu         sync.RWMutex
	bundledDir string
	learnedDir string
	registry   *RegistryClient
	bundled    []*Skill
	learned    []*Skill
	now        func() time.Time
}

// NewManager 创建技能管理器并加载现有技能。
func NewManager(bundledDir, learnedDir string, registry *RegistryClient) (*Manager, error) {
	bundledDir = strings.TrimSpace(bundledDir)
	learnedDir = strings.TrimSpace(learnedDir)
	if learnedDir == "" {
		return nil, fmt.Errorf("技能 learned_dir 不能为空")
	}
	m := &Manager{
		bundledDir: bundledDir,
		learnedDir: learnedDir,
		registry:   registry,
		now:        time.Now,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reloadLocked(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) nowString() string {
	if m.now == nil {
		return time.Now().Format(time.RFC3339)
	}
	return m.now().Format(time.RFC3339)
}

func (m *Manager) reloadLocked() error {
	var bundled []*Skill
	var err error
	if m.bundledDir != "" {
		bundled, err = loadDir(m.bundledDir, "bundled")
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(m.learnedDir, 0o755); err != nil {
		return fmt.Errorf("创建技能目录 %s: %w", m.learnedDir, err)
	}
	learned, err := loadDir(m.learnedDir, "learned")
	if err != nil {
		return err
	}
	m.bundled = bundled
	m.learned = learned
	return nil
}

// Reload 重新扫描 bundled 与 learned 目录。
func (m *Manager) Reload() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadLocked()
}

func loadDir(dir, defaultOrigin string) ([]*Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return nil, err
	}
	var out []*Skill
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirPath := filepath.Join(dir, e.Name())
		mdPath := filepath.Join(dirPath, "SKILL.md")
		if _, err := os.Stat(mdPath); os.IsNotExist(err) {
			continue
		}
		sk, err := loadOne(mdPath)
		if err != nil {
			log.Printf("[skill] WARN 跳过无效技能 %s: %v", mdPath, err)
			continue
		}
		sk.Origin = defaultOrigin
		sk.Version = 1
		if meta, merr := readMeta(sk.Dir); merr == nil && meta != nil {
			if meta.Origin != "" {
				sk.Origin = meta.Origin
			}
			if meta.Version > 0 {
				sk.Version = meta.Version
			}
			sk.UpdatedAt = meta.UpdatedAt
			sk.Source = meta.Source
			sk.Audit = meta.Audit
			sk.Findings = meta.Findings
		} else if merr != nil {
			log.Printf("[skill] WARN 读取技能元数据失败 %s: %v", dirPath, merr)
		}
		out = append(out, sk)
	}
	return out, nil
}

// List 返回合并后的技能列表：learned 同名覆盖 bundled，按名称排序。
func (m *Manager) List() []*Skill {
	m.mu.RLock()
	defer m.mu.RUnlock()
	merged := make(map[string]*Skill, len(m.bundled)+len(m.learned))
	for _, s := range m.bundled {
		merged[strings.ToLower(s.Name)] = s
	}
	for _, s := range m.learned {
		merged[strings.ToLower(s.Name)] = s
	}
	out := make([]*Skill, 0, len(merged))
	for _, s := range merged {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) findLearnedLocked(name string) *Skill {
	for _, s := range m.learned {
		if strings.EqualFold(s.Name, name) {
			return s
		}
	}
	return nil
}

func (m *Manager) findBundledLocked(name string) *Skill {
	for _, s := range m.bundled {
		if strings.EqualFold(s.Name, name) {
			return s
		}
	}
	return nil
}

// Get 按名称查找技能，learned 优先。
func (m *Manager) Get(name string) (*Skill, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s := m.findLearnedLocked(name); s != nil {
		return s, true
	}
	if s := m.findBundledLocked(name); s != nil {
		return s, true
	}
	return nil, false
}

// RenderAll 生成注入 system prompt 的全部技能文本。
func (m *Manager) RenderAll() string {
	if m == nil {
		return ""
	}
	return RenderAllSkills(m.List())
}

func validateSkillName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !skillSlugRE.MatchString(name) {
		return "", fmt.Errorf("技能名必须为 1-64 位小写字母/数字/连字符，且不能以连字符开头或结尾")
	}
	return name, nil
}

func validateDescription(desc string, required bool) (string, error) {
	desc = strings.TrimSpace(desc)
	if desc == "" {
		if required {
			return "", fmt.Errorf("description 不能为空")
		}
		return "", nil
	}
	if strings.ContainsAny(desc, "\r\n") {
		return "", fmt.Errorf("description 必须为单行")
	}
	if len([]rune(desc)) > 160 {
		return "", fmt.Errorf("description 不能超过 160 个字符")
	}
	return desc, nil
}

func validateContent(content string) (string, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return "", fmt.Errorf("content 不能为空")
	}
	if len(content) > maxSkillContentBytes {
		return "", fmt.Errorf("content 超过 %d 字节上限", maxSkillContentBytes)
	}
	if strings.ContainsRune(content, 0) {
		return "", fmt.Errorf("content 不能包含 NUL 字符")
	}
	if hiddenUnicodeRE.MatchString(content) {
		return "", fmt.Errorf("content 不能包含不可见方向控制/零宽字符")
	}
	return content, nil
}

type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

func writeSkillFile(dir, name, description, content string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fm, err := yaml.Marshal(skillFrontmatter{Name: name, Description: description})
	if err != nil {
		return err
	}
	full := "---\n" + string(fm) + "---\n\n" + strings.TrimSpace(content) + "\n"
	tmp := filepath.Join(dir, ".SKILL.md.tmp-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err := os.WriteFile(tmp, []byte(full), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "SKILL.md")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func metaPath(dir string) string { return filepath.Join(dir, ".canmao", "meta.json") }

func writeMeta(dir string, meta *Meta) error {
	if err := os.MkdirAll(filepath.Join(dir, ".canmao"), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(metaPath(dir), append(data, '\n'), 0o644)
}

func readMeta(dir string) (*Meta, error) {
	data, err := os.ReadFile(metaPath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	meta := &Meta{}
	if err := json.Unmarshal(data, meta); err != nil {
		return nil, err
	}
	return meta, nil
}

func (m *Manager) versionsDir(name string) string {
	return filepath.Join(m.learnedDir, ".versions", name)
}

func (m *Manager) saveHistoryLocked(sk *Skill) error {
	data, err := os.ReadFile(filepath.Join(sk.Dir, "SKILL.md"))
	if err != nil {
		return err
	}
	vdir := m.versionsDir(sk.Name)
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		return err
	}
	version := sk.Version
	if version <= 0 {
		version = 1
	}
	return os.WriteFile(filepath.Join(vdir, fmt.Sprintf("v%d.md", version)), data, 0o644)
}

// Create 创建一个 AI 自建技能（learned）；同名 learned 已存在时报错。
func (m *Manager) Create(name, description, content string) (*Skill, error) {
	name, err := validateSkillName(name)
	if err != nil {
		return nil, err
	}
	description, err = validateDescription(description, true)
	if err != nil {
		return nil, err
	}
	content, err = validateContent(content)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.findLearnedLocked(name) != nil {
		return nil, fmt.Errorf("技能 %s 已存在；更新请用 update", name)
	}
	dir := filepath.Join(m.learnedDir, name)
	if err := writeSkillFile(dir, name, description, content); err != nil {
		return nil, err
	}
	if err := writeMeta(dir, &Meta{Origin: "learned", Version: 1, UpdatedAt: m.nowString()}); err != nil {
		return nil, err
	}
	if err := m.reloadLocked(); err != nil {
		return nil, err
	}
	if sk := m.findLearnedLocked(name); sk != nil {
		return sk, nil
	}
	return nil, fmt.Errorf("创建后未找到技能 %s", name)
}

// Update 更新 learned/cloud 技能；更新前把当前版本存入历史。
func (m *Manager) Update(name, description, content string) (*Skill, error) {
	name, err := validateSkillName(name)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(description) == "" && strings.TrimSpace(content) == "" {
		return nil, fmt.Errorf("description 与 content 不能同时为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.findLearnedLocked(name)
	if old == nil {
		if m.findBundledLocked(name) != nil {
			return nil, fmt.Errorf("技能 %s 是内置只读技能；可用 create 新建同名技能覆盖", name)
		}
		return nil, fmt.Errorf("技能 %s 不存在", name)
	}
	desc := strings.TrimSpace(description)
	if desc == "" {
		desc = old.Description
	}
	body := content
	if strings.TrimSpace(body) == "" {
		body = old.Content
	}
	desc, err = validateDescription(desc, true)
	if err != nil {
		return nil, err
	}
	body, err = validateContent(body)
	if err != nil {
		return nil, err
	}
	if err := m.saveHistoryLocked(old); err != nil {
		return nil, fmt.Errorf("保存旧版本失败: %w", err)
	}
	newVersion := old.Version + 1
	if newVersion <= 1 {
		newVersion = 2
	}
	meta := &Meta{
		Origin: old.Origin, Version: newVersion, UpdatedAt: m.nowString(),
		Source: old.Source, Audit: old.Audit, Findings: old.Findings,
	}
	if meta.Origin == "" {
		meta.Origin = "learned"
	}
	if err := writeSkillFile(old.Dir, old.Name, desc, body); err != nil {
		return nil, err
	}
	if err := writeMeta(old.Dir, meta); err != nil {
		return nil, err
	}
	if err := m.reloadLocked(); err != nil {
		return nil, err
	}
	if sk := m.findLearnedLocked(name); sk != nil {
		return sk, nil
	}
	return nil, fmt.Errorf("更新后未找到技能 %s", name)
}

// Delete 把 learned/cloud 技能移入 .trash（可从历史恢复前先手动取回）。
func (m *Manager) Delete(name string) error {
	name = strings.TrimSpace(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.findLearnedLocked(name)
	if old == nil {
		if m.findBundledLocked(name) != nil {
			return fmt.Errorf("内置技能 %s 只读，不能删除", name)
		}
		return fmt.Errorf("技能 %s 不存在", name)
	}
	trashDir := filepath.Join(m.learnedDir, ".trash")
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return err
	}
	dest := filepath.Join(trashDir, fmt.Sprintf("%s-%d", old.Name, time.Now().UnixNano()))
	if err := os.Rename(old.Dir, dest); err != nil {
		return fmt.Errorf("删除技能失败: %w", err)
	}
	return m.reloadLocked()
}

// History 列出技能历史版本（含当前版本），按版本号从新到旧。
func (m *Manager) History(name string) ([]VersionInfo, error) {
	name = strings.TrimSpace(name)
	m.mu.RLock()
	defer m.mu.RUnlock()
	sk := m.findLearnedLocked(name)
	if sk == nil {
		return nil, fmt.Errorf("技能 %s 不存在或没有历史版本", name)
	}
	out := []VersionInfo{{Version: sk.Version, Current: true, UpdatedAt: sk.UpdatedAt}}
	entries, err := os.ReadDir(m.versionsDir(sk.Name))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "v") || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		num, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(e.Name(), "v"), ".md"))
		if err != nil || num <= 0 || num == sk.Version {
			continue
		}
		info, _ := e.Info()
		updated := ""
		if info != nil {
			updated = info.ModTime().Format(time.RFC3339)
		}
		out = append(out, VersionInfo{Version: num, UpdatedAt: updated})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out, nil
}

// Restore 把技能恢复到历史版本；恢复本身作为新版本保存，仍可再次回滚。
func (m *Manager) Restore(name string, version int) (*Skill, error) {
	name = strings.TrimSpace(name)
	if version <= 0 {
		return nil, fmt.Errorf("version 必须为正整数")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.findLearnedLocked(name)
	if old == nil {
		return nil, fmt.Errorf("技能 %s 不存在或没有历史版本", name)
	}
	if version == old.Version {
		return nil, fmt.Errorf("当前已是版本 %d", version)
	}
	data, err := os.ReadFile(filepath.Join(m.versionsDir(old.Name), fmt.Sprintf("v%d.md", version)))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("技能 %s 没有版本 %d", name, version)
		}
		return nil, err
	}
	parsed, err := parseSkillContent(string(data), old.Name, fmt.Sprintf("v%d.md", version))
	if err != nil {
		return nil, err
	}
	if err := m.saveHistoryLocked(old); err != nil {
		return nil, err
	}
	newVersion := old.Version + 1
	meta := &Meta{
		Origin: old.Origin, Version: newVersion, UpdatedAt: m.nowString(),
		Source: old.Source, Audit: old.Audit, Findings: old.Findings,
	}
	if meta.Origin == "" {
		meta.Origin = "learned"
	}
	if err := writeSkillFile(old.Dir, old.Name, parsed.Description, parsed.Content); err != nil {
		return nil, err
	}
	if err := writeMeta(old.Dir, meta); err != nil {
		return nil, err
	}
	if err := m.reloadLocked(); err != nil {
		return nil, err
	}
	if sk := m.findLearnedLocked(name); sk != nil {
		return sk, nil
	}
	return nil, fmt.Errorf("恢复后未找到技能 %s", name)
}

// ---- 云仓库 ----

// SearchCloud 搜索 ClawHub 技能。
func (m *Manager) SearchCloud(ctx context.Context, query string, limit int) ([]RemoteSummary, error) {
	if m == nil || m.registry == nil {
		return nil, fmt.Errorf("云仓库客户端未配置")
	}
	return m.registry.Search(ctx, query, limit)
}

// InspectCloud 查看技能详情与安全审计结论（不下载）。
func (m *Manager) InspectCloud(ctx context.Context, slug, owner, version string) (*RemoteSkillInfo, error) {
	if m == nil || m.registry == nil {
		return nil, fmt.Errorf("云仓库客户端未配置")
	}
	return m.registry.Inspect(ctx, slug, owner, version)
}

// InstallCloud 从 ClawHub 安装技能：必须通过远程安全审计与本地静态扫描。
func (m *Manager) InstallCloud(ctx context.Context, slug, owner, version string) (*Skill, error) {
	if m == nil || m.registry == nil {
		return nil, fmt.Errorf("云仓库客户端未配置")
	}
	slug, err := validateSkillName(slug)
	if err != nil {
		return nil, err
	}
	info, err := m.registry.Inspect(ctx, slug, owner, version)
	if err != nil {
		return nil, err
	}
	if !info.Audit.OK {
		return nil, fmt.Errorf("ClawHub 安全审计未通过，拒绝安装 %s@%s（decision=%s status=%s）：%s", slug, info.Version, info.Audit.Decision, info.Audit.Status, strings.Join(info.Audit.Reasons, "；"))
	}
	zipData, err := m.registry.Download(ctx, slug, info.Owner, info.Version)
	if err != nil {
		return nil, err
	}
	files, err := extractBundleZip(zipData)
	if err != nil {
		return nil, err
	}
	if _, err := validateBundleSkill(files, slug); err != nil {
		return nil, err
	}
	findings := ScanBundle(files)
	if HasCritical(findings) {
		return nil, fmt.Errorf("本地安全扫描未通过，拒绝安装 %s：\n%s", slug, FormatFindings(findings))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := m.findLearnedLocked(slug)
	versionNum := 1
	if existing != nil {
		versionNum = existing.Version + 1
		if versionNum <= 1 {
			versionNum = 2
		}
		if err := m.saveHistoryLocked(existing); err != nil {
			return nil, fmt.Errorf("保存旧版本失败: %w", err)
		}
	}
	if err := os.MkdirAll(m.learnedDir, 0o755); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(m.learnedDir, ".staging-"+slug+"-")
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(staging)
		}
	}()
	for rel, data := range files {
		dst := filepath.Join(staging, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return nil, err
		}
	}
	meta := &Meta{
		Origin: "cloud", Version: versionNum, UpdatedAt: m.nowString(),
		Source: &SourceInfo{Registry: m.registry.BaseURL, Slug: slug, Owner: info.Owner, Version: info.Version},
		Audit:  &info.Audit, Findings: findings,
	}
	if err := writeMeta(staging, meta); err != nil {
		return nil, err
	}
	target := filepath.Join(m.learnedDir, slug)
	if existing != nil {
		trashDir := filepath.Join(m.learnedDir, ".trash")
		if err := os.MkdirAll(trashDir, 0o755); err != nil {
			return nil, err
		}
		dest := filepath.Join(trashDir, fmt.Sprintf("%s-%d", slug, time.Now().UnixNano()))
		if err := os.Rename(existing.Dir, dest); err != nil {
			return nil, fmt.Errorf("替换旧技能失败: %w", err)
		}
	}
	if err := os.Rename(staging, target); err != nil {
		return nil, fmt.Errorf("写入技能目录失败: %w", err)
	}
	cleanup = false
	if err := m.reloadLocked(); err != nil {
		return nil, err
	}
	if sk := m.findLearnedLocked(slug); sk != nil {
		return sk, nil
	}
	return nil, fmt.Errorf("安装后未找到技能 %s", slug)
}

// UpdateCloud 按记录的云仓库来源重新安装最新版。
func (m *Manager) UpdateCloud(ctx context.Context, name string) (*Skill, error) {
	m.mu.RLock()
	sk := m.findLearnedLocked(strings.TrimSpace(name))
	var src *SourceInfo
	if sk != nil {
		if sk.Source != nil {
			cp := *sk.Source
			src = &cp
		}
		origin := sk.Origin
		if origin != "cloud" {
			src = nil
		}
	}
	m.mu.RUnlock()
	if sk == nil {
		return nil, fmt.Errorf("技能 %s 不存在", name)
	}
	if src == nil {
		return nil, fmt.Errorf("技能 %s 不是从云仓库安装的，无法云更新", name)
	}
	return m.InstallCloud(ctx, src.Slug, src.Owner, "")
}
