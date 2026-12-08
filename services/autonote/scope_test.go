package autonote

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gobot/store/memfile"
)

// TestScopeIsolationBetweenGroupsAndPrivate 是任务书 §5 的“群A/群B/私聊互相
// 检索不到”：三个作用域各写一篇，检索只能看到自己作用域的笔记与内容。
func TestScopeIsolationBetweenGroupsAndPrivate(t *testing.T) {
	svc, _, _ := newTestService(t, nil)
	cases := []struct {
		scope Scope
		id    int64
		label string
	}{
		{Scope{Kind: "group", GroupID: "group-a"}, 1, "群A"},
		{Scope{Kind: "group", GroupID: "group-b"}, 2, "群B"},
		{Scope{Kind: "private", UserID: "user-1"}, 3, "私聊"},
	}
	for _, c := range cases {
		label := c.label
		model := &fakeModel{fn: func(ctx context.Context, system, user string) (string, error) {
			return fmt.Sprintf(`{"skip":false,"title":"%s的构建代理","slug":"build-proxy","description":"%s 的代理配置",
"tags":["构建"],"project":"build","importance":2,"body":"## 结论\n%s 使用 goproxy.cn 作为构建代理。",
"index_line":"%s 的代理配置"}`, label, label, label, label), nil
		}}
		svc.SetModel(model)
		res, err := svc.Process(context.Background(), Request{Scope: c.scope, SessionID: c.id, Messages: makeTurns(5)})
		if err != nil || !res.Wrote {
			t.Fatalf("%s 应生成笔记: %+v err=%v", label, res, err)
		}
	}
	if got := len(noteFiles(t, svc.cfg.Root)); got != 3 {
		t.Fatalf("三个作用域应各有一篇, got=%d", got)
	}

	ctx := context.Background()
	for _, c := range cases {
		hits, err := svc.Search(ctx, c.scope, "构建代理 goproxy", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			t.Fatalf("%s 应检索到自己的笔记", c.label)
		}
		for _, h := range hits {
			if h.Frontmatter.Scope != c.scope.Key() {
				t.Fatalf("%s 检索到其他作用域: path=%s scope=%q", c.label, h.Path, h.Frontmatter.Scope)
			}
			if !strings.Contains(h.Snippet, c.label) {
				t.Fatalf("%s 检索到别的内容: %s", c.label, h.Snippet)
			}
			for _, other := range cases {
				if other.label != c.label && strings.Contains(h.Snippet, other.label) {
					t.Fatalf("%s 的检索结果里出现 %s 的内容: %s", c.label, other.label, h.Snippet)
				}
			}
		}
	}

	// 文件层也要能审计：每篇笔记的 frontmatter 都带 scope，且私聊笔记只落在
	// 私聊自己的目录里。
	files := noteFiles(t, svc.cfg.Root)
	for _, f := range files {
		body := readFile(t, f)
		if !strings.Contains(body, "scope: ") {
			t.Fatalf("笔记缺少 scope 元信息: %s", f)
		}
		if strings.Contains(filepath.ToSlash(f), "private-user-1") && !strings.Contains(body, "私聊") {
			t.Fatalf("私聊目录里混入了别的笔记: %s", f)
		}
	}

	// 未经作用域授权的空 scope 必须直接拒绝，不能退化成“全局检索”。
	if _, err := svc.Search(ctx, Scope{}, "goproxy", 5); err == nil {
		t.Fatal("空作用域必须拒绝检索")
	}
}

// TestPrivateNoteNotSearchableFromGroupScope 用一篇只在私聊出现的内容做交叉
// 验证：群 A 检索同一个关键词时，私聊笔记既不在结果里，也不能通过路径出现。
func TestPrivateNoteNotSearchableFromGroupScope(t *testing.T) {
	svc, _, _ := newTestService(t, nil)
	privateNote := "## 结论\n私人服务器口令位置：部署脚本的 deploy.env。"
	model := &fakeModel{fn: func(ctx context.Context, system, user string) (string, error) {
		return `{"skip":false,"title":"私人部署","slug":"private-deploy","description":"私聊里的部署记录",
"tags":["部署"],"importance":3,"body":` + quoteJSON(privateNote) + `,"index_line":"私人部署记录"}`, nil
	}}
	svc.SetModel(model)
	if res, err := svc.Process(context.Background(), Request{
		Scope: Scope{Kind: "private", UserID: "user-1"}, SessionID: 20, Messages: makeTurns(5),
	}); err != nil || !res.Wrote {
		t.Fatalf("私聊笔记应写入: %+v err=%v", res, err)
	}

	hits, err := svc.Search(context.Background(), Scope{Kind: "group", GroupID: "group-a"}, "部署 deploy 口令", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.Contains(h.Path, "private") || strings.Contains(h.Snippet, "deploy.env") {
			t.Fatalf("私聊内容出现在群检索结果里: %+v", h)
		}
	}
}

func quoteJSON(s string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n")
	return `"` + replacer.Replace(s) + `"`
}

// TestScopedSearchCannotSeeLegacyRootNotes 覆盖 TestScopesDirectoryInvisibleToRootSearch
// 的反方向：引入 scopes 子目录后，作用域检索的根是 <root>/scopes/<scope>，
// 根目录下既有的 legacy 笔记（引入 scopes 之前写的）不能被作用域检索读到；
// 反过来，根检索也不能把 scopes/ 当成普通笔记扫进来。
func TestScopedSearchCannotSeeLegacyRootNotes(t *testing.T) {
	svc, _, _ := newTestService(t, nil)
	// newTestService 的 Root 是 <tmp>/scopes，legacy 根就是 <tmp>。
	legacyRoot := filepath.Dir(svc.cfg.Root)
	legacyFS, err := memfile.New(legacyRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyFS.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	if err := legacyFS.Write(context.Background(), &memfile.Note{
		Path: "daily/2026-12-08/legacy.md",
		Frontmatter: memfile.Frontmatter{
			Name:        "旧笔记",
			Description: "引入 scopes 之前的构建代理记录",
			Status:      memfile.StatusActive,
		},
		Body: "## 结论\nlegacy-proxy 使用 old.example.com。",
	}); err != nil {
		t.Fatal(err)
	}

	scope := Scope{Kind: "group", GroupID: "group-a"}
	if res, err := svc.Process(context.Background(), Request{
		Scope: scope, SessionID: 1, Messages: makeTurns(5),
	}); err != nil || !res.Wrote {
		t.Fatalf("作用域笔记应写入: %+v err=%v", res, err)
	}

	// 方向一：作用域检索只能看到自己的根，读不到 legacy 根笔记。
	hits, err := svc.Search(context.Background(), scope, "legacy-proxy old.example.com", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.HasSuffix(h.Path, "legacy.md") ||
			strings.Contains(h.Snippet, "legacy-proxy") ||
			strings.Contains(h.Snippet, "old.example.com") {
			t.Fatalf("作用域检索读到了 legacy 根笔记: %+v", h)
		}
	}

	// 方向二：根检索能看到 legacy 笔记，但看不到 scopes/ 下的作用域笔记。
	legacyFS.SetSearcher(memfile.NewHybridSearcher(legacyFS, nil))
	legacyHits, err := legacyFS.Search(context.Background(), "legacy-proxy", memfile.SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyHits) == 0 {
		t.Fatal("根检索应能看到 legacy 笔记")
	}
	for _, h := range legacyHits {
		if strings.HasPrefix(h.Path, "scopes/") {
			t.Fatalf("根检索不应命中 scopes/ 下的笔记: %s", h.Path)
		}
	}
	scopedHits, err := legacyFS.Search(context.Background(), "goproxy 构建代理", memfile.SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range scopedHits {
		if strings.HasPrefix(h.Path, "scopes/") {
			t.Fatalf("根检索不应把 scopes/ 当普通笔记: %s", h.Path)
		}
	}
}

func TestScopeDirIsPerScope(t *testing.T) {
	svc, _, _ := newTestService(t, nil)
	if _, err := svc.Process(context.Background(), Request{Scope: Scope{Kind: "group", GroupID: "a"}, SessionID: 1, Messages: makeTurns(5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Process(context.Background(), Request{Scope: Scope{Kind: "group", GroupID: "b"}, SessionID: 2, Messages: makeTurns(5)}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(svc.cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) != 2 {
		t.Fatalf("两个群应有两个独立根目录, got=%v", dirs)
	}
}
