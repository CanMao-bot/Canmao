// Package memfile 实现人可读的记忆文件层：markdown + YAML frontmatter +
// [[wikilink]] 双向图 + 原子写，以及基于文件切块的 BM25/向量融合检索。
//
// 设计优先级：可被人和别的 agent 直接读、可 git diff、索引失效时不撒谎，
// 检索指标排在后面。所有缓存都落在 <root>/index/，可随时删除重建。
package memfile

import (
	"fmt"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// 笔记状态。superseded 表示已被新版本取代，invalid 表示内容有误；
// 两者默认不参与检索，但文件保留可追溯。
const (
	StatusActive     = "active"
	StatusSuperseded = "superseded"
	StatusInvalid    = "invalid"
)

// Frontmatter 是笔记头部的结构化元信息。
// 时间统一用字符串保存（RFC3339 或用户自己的写法），保证读进来再写出去
// 不会被 Go 的时间格式悄悄改写，git diff 干净。
type Frontmatter struct {
	Name        string   `yaml:"name,omitempty"`
	Description string   `yaml:"description,omitempty"`
	Tags        []string `yaml:"tags,omitempty"`
	Project     string   `yaml:"project,omitempty"`
	// Scope 是笔记的可见范围（如 group:<群标识> / private:<用户标识>）。
	// 检索默认不限制；带 Scopes 过滤时没有 scope 的旧笔记不会出现。
	Scope        string                 `yaml:"scope,omitempty"`
	Importance   int                    `yaml:"importance,omitempty"`
	Status       string                 `yaml:"status,omitempty"`
	CreatedAt    string                 `yaml:"created_at,omitempty"`
	UpdatedAt    string                 `yaml:"updated_at,omitempty"`
	SupersededBy string                 `yaml:"superseded_by,omitempty"`
	Extra        map[string]interface{} `yaml:",inline"`
}

// EffectiveStatus 返回可直接用于过滤的状态；空值或无法识别的值按 active 处理，
// 避免一篇写错 status 的笔记从检索里静默消失。
func (f Frontmatter) EffectiveStatus() string {
	s := strings.ToLower(strings.TrimSpace(f.Status))
	switch s {
	case StatusActive, StatusSuperseded, StatusInvalid:
		return s
	default:
		return StatusActive
	}
}

// ValidStatus 判断给定的 status 是否是约定枚举（空串视为 active）。
func ValidStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", StatusActive, StatusSuperseded, StatusInvalid:
		return true
	}
	return false
}

// Document 是一篇已解析的笔记。BodyStartLine 是正文在文件中的起始行号
// （1-based），供行号定位与切块使用。
type Document struct {
	Path           string
	Frontmatter    Frontmatter
	HasFrontmatter bool
	Body           string
	BodyStartLine  int
	Raw            string
}

// Note 是待写入的一篇笔记。Path 为相对记忆根目录的 slash 路径。
type Note struct {
	Path        string
	Frontmatter Frontmatter
	Body        string
}

const frontmatterDelimiter = "---"

// ParseDocument 解析文件内容。frontmatter 缺失或不合法时降级为“整篇当正文”，
// 不返回错误，也不 panic —— 记忆文件可能是人手工改坏的，不能因此让进程倒下。
func ParseDocument(relPath, raw string) *Document {
	raw = strings.TrimPrefix(raw, "\ufeff")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")

	doc := &Document{Path: relPath, Raw: raw, BodyStartLine: 1}
	lines := strings.Split(raw, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != frontmatterDelimiter {
		doc.Body = trimTrailingNewlines(raw)
		return doc
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == frontmatterDelimiter || trimmed == "..." {
			end = i
			break
		}
	}
	if end < 0 {
		doc.Body = trimTrailingNewlines(raw)
		return doc
	}
	var fm Frontmatter
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &fm); err != nil {
		doc.Body = trimTrailingNewlines(raw)
		return doc
	}
	doc.HasFrontmatter = true
	doc.Frontmatter = fm
	doc.Body = trimTrailingNewlines(strings.Join(lines[end+1:], "\n"))
	doc.BodyStartLine = end + 2
	return doc
}

// Render 把笔记渲染成文件内容。正文尾部的换行会被规范化成恰好一个，
// 保证“读出 → 写回”内容稳定，不产生无意义的 git diff。
func Render(n *Note) (string, error) {
	fm := n.Frontmatter
	if fm.Status == "" {
		fm.Status = StatusActive
	}
	if !ValidStatus(fm.Status) {
		return "", fmt.Errorf("未知的 status %q（只允许 active/superseded/invalid）", fm.Status)
	}
	head, err := yaml.Marshal(&fm)
	if err != nil {
		return "", fmt.Errorf("序列化 frontmatter: %w", err)
	}
	yamlText := strings.TrimRight(string(head), "\n")
	if yamlText == "{}" {
		yamlText = ""
	}
	var b strings.Builder
	b.WriteString(frontmatterDelimiter)
	b.WriteString("\n")
	if yamlText != "" {
		b.WriteString(yamlText)
		b.WriteString("\n")
	}
	b.WriteString(frontmatterDelimiter)
	b.WriteString("\n")
	body := trimTrailingNewlines(n.Body)
	if body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	return b.String(), nil
}

func trimTrailingNewlines(s string) string {
	return strings.TrimRight(s, "\n")
}

// NormalizeRelPath 校验并规范化相对路径，拒绝绝对路径与目录穿越。
func NormalizeRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" {
		return "", fmt.Errorf("路径不能为空")
	}
	if strings.HasPrefix(rel, "/") || (len(rel) > 1 && rel[1] == ':') {
		return "", fmt.Errorf("路径必须是相对记忆根目录的路径: %q", rel)
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("路径越界: %q", rel)
	}
	return clean, nil
}
