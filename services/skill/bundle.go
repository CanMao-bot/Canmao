package skill

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// extractBundleZip 安全解压技能 ZIP：拒绝路径穿越、符号链接、超限文件与元数据目录。
func extractBundleZip(data []byte) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("解析技能 ZIP: %w", err)
	}
	files := make(map[string][]byte)
	total := int64(0)
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.HasSuffix(name, "/") || f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 || !f.Mode().IsRegular() {
			return nil, fmt.Errorf("技能包含非普通文件或符号链接: %s", name)
		}
		clean := path.Clean(name)
		if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || strings.HasPrefix(clean, "/") || strings.ContainsAny(clean, ":\x00") {
			return nil, fmt.Errorf("技能包含不安全路径: %s", name)
		}
		if shouldSkipBundlePath(clean) {
			continue
		}
		if len(files) >= MaxBundleFiles {
			return nil, fmt.Errorf("技能文件数超过上限 %d", MaxBundleFiles)
		}
		if f.UncompressedSize64 > MaxFileBytes {
			return nil, fmt.Errorf("技能文件 %s 超过单文件上限 %d 字节", clean, MaxFileBytes)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("读取技能文件 %s: %w", clean, err)
		}
		buf, err := io.ReadAll(io.LimitReader(rc, MaxFileBytes+1))
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("读取技能文件 %s: %w", clean, err)
		}
		if len(buf) > MaxFileBytes {
			return nil, fmt.Errorf("技能文件 %s 超过单文件上限 %d 字节", clean, MaxFileBytes)
		}
		total += int64(len(buf))
		if total > MaxBundleBytes {
			return nil, fmt.Errorf("技能包解压后超过总大小上限 %d 字节", MaxBundleBytes)
		}
		if _, exists := files[clean]; exists {
			return nil, fmt.Errorf("技能包包含重复路径: %s", clean)
		}
		files[clean] = buf
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("技能包为空")
	}
	return normalizeBundleRoot(files)
}

func shouldSkipBundlePath(p string) bool {
	first := p
	if i := strings.IndexByte(p, '/'); i >= 0 {
		first = p[:i]
	}
	switch first {
	case ".canmao", ".clawhub", ".clawdhub", ".git", "__MACOSX":
		return true
	}
	base := path.Base(p)
	return base == ".DS_Store"
}

// normalizeBundleRoot 定位技能根目录：允许 SKILL.md 直接在 ZIP 根，或位于唯一顶层目录内。
func normalizeBundleRoot(files map[string][]byte) (map[string][]byte, error) {
	rootSkill := func(name string) bool {
		switch strings.ToLower(name) {
		case "skill.md", "skills.md":
			return true
		}
		return false
	}
	prefix := ""
	if !hasRootSkill(files, rootSkill) {
		// 找所有文件共同的唯一顶层目录
		var top string
		for p := range files {
			i := strings.IndexByte(p, '/')
			if i <= 0 {
				top = ""
				break
			}
			if top == "" {
				top = p[:i]
			} else if top != p[:i] {
				top = ""
				break
			}
		}
		if top == "" {
			return nil, fmt.Errorf("技能包缺少 SKILL.md")
		}
		prefix = top + "/"
	}
	out := make(map[string][]byte, len(files))
	foundSkill := false
	for p, data := range files {
		rel := p
		if prefix != "" {
			if !strings.HasPrefix(p, prefix) {
				continue
			}
			rel = strings.TrimPrefix(p, prefix)
		}
		if rel == "" || strings.Contains(rel, "..") {
			return nil, fmt.Errorf("技能包含不安全路径: %s", p)
		}
		if !strings.Contains(rel, "/") && rootSkill(rel) {
			if foundSkill {
				return nil, fmt.Errorf("技能包包含多个 SKILL.md")
			}
			foundSkill = true
			out["SKILL.md"] = data
			continue
		}
		out[rel] = data
	}
	if !foundSkill {
		return nil, fmt.Errorf("技能包缺少 SKILL.md")
	}
	return out, nil
}

func hasRootSkill(files map[string][]byte, match func(string) bool) bool {
	for p := range files {
		if !strings.Contains(p, "/") && match(p) {
			return true
		}
	}
	return false
}

// validateBundleSkill 校验技能名与 SKILL.md，返回解析后的技能（Dir 为空）。
func validateBundleSkill(files map[string][]byte, slug string) (*Skill, error) {
	data, ok := files["SKILL.md"]
	if !ok {
		return nil, fmt.Errorf("技能包缺少 SKILL.md")
	}
	sk, err := parseSkillContent(string(data), slug, "SKILL.md")
	if err != nil {
		return nil, err
	}
	if sk.Name != "" && !strings.EqualFold(sk.Name, slug) {
		return nil, fmt.Errorf("技能 frontmatter name=%q 与 slug=%q 不一致", sk.Name, slug)
	}
	if strings.TrimSpace(sk.Content) == "" {
		return nil, fmt.Errorf("SKILL.md 正文不能为空")
	}
	return sk, nil
}
