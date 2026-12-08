package memfile

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FS 是记忆文件层的根。所有路径参数都是相对根目录的 slash 路径。
type FS struct {
	root string

	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	indexMu  sync.Mutex
	searcher Searcher
}

// New 打开（必要时创建）记忆根目录。
func New(root string) (*FS, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("记忆目录不能为空")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("解析记忆目录: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("创建记忆目录: %w", err)
	}
	return &FS{root: abs, locks: map[string]*sync.Mutex{}}, nil
}

// Root 返回绝对根目录。
func (f *FS) Root() string { return f.root }

// EnsureLayout 建出对齐 QwenPaw 的目录布局；已存在时保持原样（幂等）。
func (f *FS) EnsureLayout() error {
	for _, dir := range []string{"daily", "digest/personal", "digest/procedure", "digest/wiki", "index"} {
		if err := os.MkdirAll(filepath.Join(f.root, filepath.FromSlash(dir)), 0o755); err != nil {
			return fmt.Errorf("创建 %s: %w", dir, err)
		}
	}
	// 索引缓存不进 git，让记忆目录本身保持“可 diff”的干净状态。
	gitignore := filepath.Join(f.root, "index", ".gitignore")
	if _, err := os.Stat(gitignore); os.IsNotExist(err) {
		content := "# 检索缓存，可随时删除重建；不参与版本管理\n*\n!.gitignore\n"
		if err := os.WriteFile(gitignore, []byte(content), 0o644); err != nil {
			return fmt.Errorf("写入 index/.gitignore: %w", err)
		}
	}
	memoryPath := filepath.Join(f.root, "MEMORY.md")
	if _, err := os.Stat(memoryPath); os.IsNotExist(err) {
		now := time.Now().Format(time.RFC3339)
		body := "# 长期记忆\n\n> 人可读、可 git diff 的长期记忆。\n" +
			"> `daily/` 存每日索引与主题笔记，`digest/` 存蒸馏后的稳定知识。\n"
		rendered, rerr := Render(&Note{
			Path: "MEMORY.md",
			Frontmatter: Frontmatter{
				Name:        "MEMORY",
				Description: "长期记忆：稳定事实、偏好与决定",
				Tags:        []string{"memory"},
				Status:      StatusActive,
				CreatedAt:   now,
				UpdatedAt:   now,
			},
			Body: body,
		})
		if rerr != nil {
			return rerr
		}
		if err := f.atomicWrite("MEMORY.md", []byte(rendered)); err != nil {
			return err
		}
	}
	return nil
}

func (f *FS) abs(rel string) (string, string, error) {
	clean, err := NormalizeRelPath(rel)
	if err != nil {
		return "", "", err
	}
	return clean, filepath.Join(f.root, filepath.FromSlash(clean)), nil
}

func (f *FS) lockFor(rel string) *sync.Mutex {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.locks[rel]
	if !ok {
		l = &sync.Mutex{}
		f.locks[rel] = l
	}
	return l
}

// Read 读取并解析一篇笔记。
func (f *FS) Read(ctx context.Context, rel string) (*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean, absPath, err := f.abs(rel)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	return ParseDocument(clean, string(data)), nil
}

// Write 原子写入一篇笔记（临时文件 + rename）。并发写同一路径时，
// 最终内容一定是某一次调用的完整版本，不会出现半截。
func (f *FS) Write(ctx context.Context, n *Note) error {
	if n == nil {
		return fmt.Errorf("笔记不能为空")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, _, err := f.abs(n.Path)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(strings.ToLower(clean), ".md") {
		return fmt.Errorf("笔记必须是 .md 文件: %q", clean)
	}
	if !ValidStatus(n.Frontmatter.Status) {
		return fmt.Errorf("未知的 status %q（只允许 active/superseded/invalid）", n.Frontmatter.Status)
	}
	now := time.Now().Format(time.RFC3339)
	if n.Frontmatter.Status == "" {
		n.Frontmatter.Status = StatusActive
	}
	if n.Frontmatter.CreatedAt == "" {
		n.Frontmatter.CreatedAt = now
	}
	if n.Frontmatter.UpdatedAt == "" {
		n.Frontmatter.UpdatedAt = now
	}
	if len(n.Frontmatter.Tags) > 0 {
		seen := map[string]bool{}
		tags := make([]string, 0, len(n.Frontmatter.Tags))
		for _, t := range n.Frontmatter.Tags {
			t = strings.TrimSpace(t)
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			tags = append(tags, t)
		}
		n.Frontmatter.Tags = tags
	}
	rendered, err := Render(n)
	if err != nil {
		return err
	}
	lock := f.lockFor(clean)
	lock.Lock()
	defer lock.Unlock()
	return f.atomicWrite(clean, []byte(rendered))
}

// Append 在正文末尾追加内容；文件不存在则新建。Append 会刷新 updated_at，
// 但保留 created_at 与其它元信息。
func (f *FS) Append(ctx context.Context, rel, body string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, absPath, err := f.abs(rel)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(strings.ToLower(clean), ".md") {
		return fmt.Errorf("笔记必须是 .md 文件: %q", clean)
	}
	lock := f.lockFor(clean)
	lock.Lock()
	defer lock.Unlock()

	now := time.Now().Format(time.RFC3339)
	var doc *Document
	data, rerr := os.ReadFile(absPath)
	switch {
	case rerr == nil:
		doc = ParseDocument(clean, string(data))
	case os.IsNotExist(rerr):
		doc = &Document{Path: clean}
	default:
		return rerr
	}
	fm := doc.Frontmatter
	if !doc.HasFrontmatter {
		fm = Frontmatter{}
	}
	if fm.Status == "" {
		fm.Status = StatusActive
	}
	if fm.CreatedAt == "" {
		fm.CreatedAt = now
	}
	fm.UpdatedAt = now
	merged := doc.Body
	if merged != "" && strings.TrimSpace(body) != "" {
		merged = strings.TrimRight(merged, "\n") + "\n\n" + strings.TrimLeft(body, "\n")
	} else {
		merged = strings.TrimRight(merged, "\n") + strings.TrimLeft(body, "\n")
	}
	rendered, err := Render(&Note{Path: clean, Frontmatter: fm, Body: merged})
	if err != nil {
		return err
	}
	return f.atomicWrite(clean, []byte(rendered))
}

// atomicWrite 写临时文件后 rename 覆盖目标。同目录 rename 在 Windows/Linux 上
// 都是原子替换，读方只会看到旧版或新版。
func (f *FS) atomicWrite(rel string, data []byte) error {
	_, absPath, err := f.abs(rel)
	if err != nil {
		return err
	}
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".memfile-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// Filter 是列表/检索共用的元信息过滤条件。
// Status 为空时只看 active；传 "all" 或 "*" 表示不过滤状态。
// Tags 要求全部命中；Project 为空表示不限制。
// Scopes 为空表示不限制；非空时 scope 必须精确命中其中之一（用于群/私聊隔离）。
type Filter struct {
	Status  []string
	Tags    []string
	Project string
	Scopes  []string
}

// Match 判断一条元信息是否满足过滤条件。
func (fl Filter) Match(fm Frontmatter) bool {
	status := fm.EffectiveStatus()
	anyStatus := len(fl.Status) == 0
	if len(fl.Status) > 0 {
		for _, s := range fl.Status {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "all" || s == "*" {
				anyStatus = true
				break
			}
			if s == status {
				anyStatus = true
				break
			}
		}
		if !anyStatus {
			return false
		}
	} else if status != StatusActive {
		return false
	}
	if fl.Project != "" && !strings.EqualFold(strings.TrimSpace(fm.Project), strings.TrimSpace(fl.Project)) {
		return false
	}
	if len(fl.Scopes) > 0 {
		scope := strings.TrimSpace(fm.Scope)
		matched := false
		for _, want := range fl.Scopes {
			if want = strings.TrimSpace(want); want != "" && strings.EqualFold(scope, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, want := range fl.Tags {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		found := false
		for _, tag := range fm.Tags {
			if strings.EqualFold(strings.TrimSpace(tag), want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

type noteFile struct {
	Rel string
	Abs string
}

// walkNotes 遍历根目录下所有 markdown 笔记，跳过 index/ 缓存与隐藏文件。
func (f *FS) walkNotes() ([]noteFile, error) {
	var out []noteFile
	err := filepath.WalkDir(f.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == f.root {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			rel, rerr := filepath.Rel(f.root, p)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "index" || relSlash == "scopes" {
				// index 是检索缓存；scopes 是自动笔记按作用域拆分的独立根目录，
				// 必须由各自的 FS 检索，不能让根目录的检索把它们混在一起。
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		rel, rerr := filepath.Rel(f.root, p)
		if rerr != nil {
			return rerr
		}
		out = append(out, noteFile{Rel: path.Clean(filepath.ToSlash(rel)), Abs: p})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// List 返回全部笔记（含 superseded/invalid，便于追溯）。
func (f *FS) List(ctx context.Context) ([]*Document, error) {
	return f.ListFiltered(ctx, Filter{Status: []string{"all"}})
}

// ListFiltered 返回满足过滤条件的笔记。
func (f *FS) ListFiltered(ctx context.Context, filter Filter) ([]*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files, err := f.walkNotes()
	if err != nil {
		return nil, err
	}
	var out []*Document
	for _, nf := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, rerr := os.ReadFile(nf.Abs)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				continue
			}
			return nil, rerr
		}
		doc := ParseDocument(nf.Rel, string(data))
		if !filter.Match(doc.Frontmatter) {
			continue
		}
		out = append(out, doc)
	}
	return out, nil
}

// ListByDay 返回某一天的日记索引 daily/<day>.md 与该天的全部主题笔记，
// 索引文件排在最前，其余按路径排序。
func (f *FS) ListByDay(ctx context.Context, day string) ([]*Document, error) {
	if _, err := time.Parse("2006-01-02", day); err != nil {
		return nil, fmt.Errorf("日期必须为 YYYY-MM-DD: %q", day)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var paths []string
	indexPath := "daily/" + day + ".md"
	if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(indexPath))); err == nil {
		paths = append(paths, indexPath)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	dir := filepath.Join(f.root, "daily", day)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var topics []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		topics = append(topics, "daily/"+day+"/"+e.Name())
	}
	sort.Strings(topics)
	paths = append(paths, topics...)
	out := make([]*Document, 0, len(paths))
	for _, p := range paths {
		doc, rerr := f.Read(ctx, p)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				continue
			}
			return nil, rerr
		}
		out = append(out, doc)
	}
	return out, nil
}

// Graph 扫描全部笔记并构建双向链接图（包含 superseded/invalid，保留可追溯）。
func (f *FS) Graph(ctx context.Context) (*Graph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files, err := f.walkNotes()
	if err != nil {
		return nil, err
	}
	docs := make(map[string]*Document, len(files))
	exists := make(map[string]bool, len(files))
	for _, nf := range files {
		exists[nf.Rel] = true
	}
	for _, nf := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, rerr := os.ReadFile(nf.Abs)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				continue
			}
			return nil, rerr
		}
		docs[nf.Rel] = ParseDocument(nf.Rel, string(data))
	}
	g := &Graph{Out: map[string][]Link{}, In: map[string][]Backlink{}}
	for rel, doc := range docs {
		for _, l := range ParseLinks(doc.Body) {
			target := resolveLinkTarget(rel, l.Target, func(p string) bool { return exists[p] })
			link := Link{Target: target, Raw: l.Raw, Alias: l.Alias}
			g.Out[rel] = append(g.Out[rel], link)
			g.In[target] = append(g.In[target], Backlink{From: rel, Raw: l.Raw, Alias: l.Alias})
		}
	}
	for k := range g.Out {
		sort.Slice(g.Out[k], func(i, j int) bool { return g.Out[k][i].Target < g.Out[k][j].Target })
	}
	for k := range g.In {
		sort.Slice(g.In[k], func(i, j int) bool {
			if g.In[k][i].From == g.In[k][j].From {
				return g.In[k][i].Raw < g.In[k][j].Raw
			}
			return g.In[k][i].From < g.In[k][j].From
		})
	}
	return g, nil
}

// Backlinks 返回引用了 rel 的笔记。
func (f *FS) Backlinks(ctx context.Context, rel string) ([]Backlink, error) {
	clean, err := NormalizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	g, err := f.Graph(ctx)
	if err != nil {
		return nil, err
	}
	return g.In[clean], nil
}

// Links 返回 rel 指向的笔记。
func (f *FS) Links(ctx context.Context, rel string) ([]Link, error) {
	clean, err := NormalizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	g, err := f.Graph(ctx)
	if err != nil {
		return nil, err
	}
	return g.Out[clean], nil
}
