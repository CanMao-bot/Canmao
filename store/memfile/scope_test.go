package memfile

import (
	"context"
	"strings"
	"testing"
)

func writeScopedNote(t *testing.T, fs *FS, rel, scope, body string) {
	t.Helper()
	err := fs.Write(context.Background(), &Note{
		Path: rel,
		Frontmatter: Frontmatter{
			Name:        "构建代理",
			Description: "GOPROXY 配置",
			Tags:        []string{"build"},
			Scope:       scope,
			Status:      StatusActive,
		},
		Body: body,
	})
	if err != nil {
		t.Fatalf("写入 %s: %v", rel, err)
	}
}

// TestScopeFilterIsolatesNotes 锁死“检索过滤支持 scope”：
// 不带过滤时都能看到；带 Scopes 时只能看到命中的作用域，且没有 scope 的
// 旧笔记不会混进按作用域过滤的结果里。
func TestScopeFilterIsolatesNotes(t *testing.T) {
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs.SetSearcher(NewHybridSearcher(fs, nil))
	writeScopedNote(t, fs, "daily/2026-12-08/group-a.md", "group:group-a", "## 结论\n群 A 使用 goproxy.cn 作为构建代理。")
	writeScopedNote(t, fs, "daily/2026-12-08/group-b.md", "group:group-b", "## 结论\n群 B 使用 goproxy.cn 作为构建代理。")
	writeScopedNote(t, fs, "daily/2026-12-08/private.md", "private:user-1", "## 结论\n私聊里配置 goproxy.cn 构建代理。")
	writeScopedNote(t, fs, "daily/2026-12-08/legacy.md", "", "## 结论\n旧笔记没有 scope，也提到 goproxy.cn 构建代理。")

	ctx := context.Background()
	const query = "构建代理 goproxy"
	all, err := fs.Search(ctx, query, SearchOptions{MaxResults: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("不过滤时应看到 4 篇, got=%d", len(all))
	}

	for _, scope := range []string{"group:group-a", "group:group-b", "private:user-1"} {
		hits, err := fs.Search(ctx, query, SearchOptions{Filter: Filter{Scopes: []string{scope}}, MaxResults: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			t.Fatalf("作用域 %s 应能检索到自己的笔记", scope)
		}
		for _, h := range hits {
			if h.Frontmatter.Scope != scope {
				t.Fatalf("作用域 %s 检索到 %s（scope=%q）", scope, h.Path, h.Frontmatter.Scope)
			}
		}
	}
}

// TestScopesDirectoryInvisibleToRootSearch：自动笔记的 scope 根目录放在
// <root>/scopes 下，根目录检索不能把它们混进来（否则等于所有群共用一份记忆）。
func TestScopesDirectoryInvisibleToRootSearch(t *testing.T) {
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	fs.SetSearcher(NewHybridSearcher(fs, nil))
	writeScopedNote(t, fs, "scopes/group-a-hash/daily/2026-12-08/note.md", "group:group-a", "## 结论\n群 A 的 goproxy.cn 配置。")

	ctx := context.Background()
	docs, err := fs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if strings.HasPrefix(doc.Path, "scopes/") {
			t.Fatalf("根目录 List 不应包含作用域笔记: %s", doc.Path)
		}
	}
	hits, err := fs.Search(ctx, "goproxy 配置", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.HasPrefix(h.Path, "scopes/") {
			t.Fatalf("根目录检索不应命中作用域笔记: %s", h.Path)
		}
	}
	// 但通过作用域自己的根仍然可读（这里直接按路径读，验证文件层可用）。
	if _, err := fs.Read(ctx, "scopes/group-a-hash/daily/2026-12-08/note.md"); err != nil {
		t.Fatalf("作用域笔记应可读取: %v", err)
	}
}
