package memfile

import (
	"path"
	"regexp"
	"strings"
)

// Link 是一条从正文解析出的出链。
type Link struct {
	Target string // 规范化后的目标路径（能解析到真实文件时）；否则是清理过的原始目标
	Raw    string // [[ ]] 里的原文
	Alias  string // | 后面的显示名，可为空
}

// Backlink 是一条反向链接，记录谁引用了我。
type Backlink struct {
	From  string // 引用方路径
	Raw   string
	Alias string
}

// Graph 是双向链接图。
type Graph struct {
	Out map[string][]Link
	In  map[string][]Backlink
}

var wikilinkPattern = regexp.MustCompile(`\[\[([^\[\]\n]+)\]\]`)

// ParseLinks 解析正文中的 [[target]] 与 [[path/to/file.md|显示名]]。
// 围栏代码块与行内代码里的 [[...]] 不算链接（否则示例代码会污染图）。
func ParseLinks(text string) []Link {
	text = stripCode(text)
	var out []Link
	for _, m := range wikilinkPattern.FindAllStringSubmatch(text, -1) {
		raw := strings.TrimSpace(m[1])
		if raw == "" {
			continue
		}
		target, alias := raw, ""
		if i := strings.Index(raw, "|"); i >= 0 {
			target = strings.TrimSpace(raw[:i])
			alias = strings.TrimSpace(raw[i+1:])
		}
		if i := strings.Index(target, "#"); i >= 0 {
			target = strings.TrimSpace(target[:i])
		}
		if target == "" {
			continue
		}
		out = append(out, Link{Target: target, Raw: raw, Alias: alias})
	}
	return out
}

// stripCode 去掉围栏代码块和行内代码，避免把代码示例里的双链当真。
func stripCode(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	fence := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fence == "" && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			fence = trimmed[:3]
			out = append(out, "")
			continue
		}
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			out = append(out, "")
			continue
		}
		out = append(out, stripInlineCode(line))
	}
	return strings.Join(out, "\n")
}

func stripInlineCode(line string) string {
	var b strings.Builder
	inCode := false
	for _, r := range line {
		if r == '`' {
			inCode = !inCode
			continue
		}
		if !inCode {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// resolveLinkTarget 把链接目标解析成记忆根目录下的规范相对路径。
// 依次尝试：相对当前文件目录 → 相对根目录 → 补 .md 后同上。
// 都找不到时保留清理过的目标原文，这样断链仍然可见、可排查。
func resolveLinkTarget(from, target string, exists func(string) bool) string {
	target = strings.TrimSpace(strings.ReplaceAll(target, "\\", "/"))
	target = strings.TrimPrefix(target, "./")
	if target == "" {
		return ""
	}
	cleaned := path.Clean(target)
	baseDir := path.Dir(from)
	var candidates []string
	if !strings.HasPrefix(cleaned, "/") && cleaned != ".." && !strings.HasPrefix(cleaned, "../") {
		candidates = append(candidates, path.Join(baseDir, cleaned))
	}
	candidates = append(candidates, strings.TrimPrefix(cleaned, "/"))
	withMD := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if !strings.HasSuffix(strings.ToLower(c), ".md") {
			withMD = append(withMD, c+".md")
		}
	}
	candidates = append(candidates, withMD...)
	for _, c := range candidates {
		c = path.Clean(strings.TrimPrefix(c, "./"))
		if exists(c) {
			return c
		}
	}
	return cleaned
}
