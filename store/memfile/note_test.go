package memfile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestEnsureLayoutCreatesQwenPawLikeTree(t *testing.T) {
	f := newTestFS(t)
	if err := f.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"daily", "digest/personal", "digest/procedure", "digest/wiki", "index"} {
		if info, err := os.Stat(filepath.Join(f.Root(), filepath.FromSlash(dir))); err != nil || !info.IsDir() {
			t.Fatalf("missing dir %s: %v", dir, err)
		}
	}
	memory, err := f.Read(context.Background(), "MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(memory.Body, "# 长期记忆") || memory.Frontmatter.EffectiveStatus() != StatusActive {
		t.Fatalf("MEMORY.md seed unexpected: %#v %q", memory.Frontmatter, memory.Body)
	}
	if err := f.EnsureLayout(); err != nil {
		t.Fatalf("EnsureLayout not idempotent: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(f.Root(), "index", ".gitignore"))
	if len(matches) != 1 {
		t.Fatal("index/.gitignore not created")
	}
}

func TestAppendKeepsFrontmatterAndRefreshesUpdatedAt(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	n := &Note{
		Path:        "daily/2026-12-08/coffee.md",
		Frontmatter: Frontmatter{Name: "咖啡", Status: StatusActive, CreatedAt: "2026-12-08T08:00:00Z", UpdatedAt: "2026-12-08T08:00:00Z"},
		Body:        "第一段",
	}
	if err := f.Write(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := f.Append(ctx, n.Path, "第二段"); err != nil {
		t.Fatal(err)
	}
	doc, err := f.Read(ctx, n.Path)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Frontmatter.Name != "咖啡" || doc.Frontmatter.CreatedAt != "2026-12-08T08:00:00Z" {
		t.Fatalf("append lost frontmatter: %#v", doc.Frontmatter)
	}
	if doc.Frontmatter.UpdatedAt == "2026-12-08T08:00:00Z" {
		t.Fatal("append did not refresh updated_at")
	}
	if doc.Body != "第一段\n\n第二段" {
		t.Fatalf("body = %q", doc.Body)
	}
	if err := f.Append(ctx, "daily/2026-12-08/new.md", "新内容"); err != nil {
		t.Fatal(err)
	}
	created, err := f.Read(ctx, "daily/2026-12-08/new.md")
	if err != nil || created.Body != "新内容" || !created.HasFrontmatter {
		t.Fatalf("append-create = %#v, %v", created, err)
	}
}

func TestConcurrentWritesStayWhole(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	const writers = 24
	bodies := make([]string, writers)
	for i := range bodies {
		bodies[i] = fmt.Sprintf("版本-%02d\n", i) + strings.Repeat(fmt.Sprintf("第%d行的完整内容；", i), 400)
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := f.Write(ctx, &Note{Path: "daily/2026-12-08/race.md", Body: bodies[i]}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	doc, err := f.Read(ctx, "daily/2026-12-08/race.md")
	if err != nil {
		t.Fatal(err)
	}
	matched := false
	for _, b := range bodies {
		if doc.Body == strings.TrimRight(b, "\n") {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("concurrent write produced mixed content (len=%d)", len(doc.Body))
	}
	entries, err := os.ReadDir(filepath.Join(f.Root(), "daily", "2026-12-08"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestPathTraversalAndNonMarkdownRejected(t *testing.T) {
	f := newTestFS(t)
	for _, p := range []string{"../escape.md", "daily/../../x.md", "/abs/x.md", "C:/x.md", ""} {
		if err := f.Write(context.Background(), &Note{Path: p}); err == nil {
			t.Fatalf("path %q accepted", p)
		}
	}
	if err := f.Write(context.Background(), &Note{Path: "daily/notes.txt"}); err == nil {
		t.Fatal("non-markdown note accepted")
	}
}

func TestStatusFilteringDefaultAndTraceable(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	docs := map[string]string{
		"digest/personal/active.md":      StatusActive,
		"digest/personal/old.md":         StatusSuperseded,
		"digest/personal/broken.md":      StatusInvalid,
		"daily/2026-12-08/active-day.md": StatusActive,
	}
	for p, status := range docs {
		fm := Frontmatter{Status: status}
		if status == StatusSuperseded {
			fm.SupersededBy = "digest/personal/active.md"
		}
		if err := f.Write(ctx, &Note{Path: p, Frontmatter: fm, Body: "内容 " + p}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := f.List(ctx)
	if err != nil || len(all) != len(docs) {
		t.Fatalf("List all = %d, %v", len(all), err)
	}
	active, err := f.ListFiltered(ctx, Filter{})
	if err != nil || len(active) != 2 {
		t.Fatalf("default filter = %d, %v", len(active), err)
	}
	superseded, err := f.ListFiltered(ctx, Filter{Status: []string{StatusSuperseded}})
	if err != nil || len(superseded) != 1 || superseded[0].Frontmatter.SupersededBy != "digest/personal/active.md" {
		t.Fatalf("superseded filter = %#v, %v", superseded, err)
	}
	doc, err := f.Read(ctx, "digest/personal/old.md")
	if err != nil || doc.Frontmatter.EffectiveStatus() != StatusSuperseded {
		t.Fatalf("superseded note not readable: %v", err)
	}
}

func TestListByDay(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	day := "2026-12-08"
	for _, p := range []string{"daily/" + day + ".md", "daily/" + day + "/b.md", "daily/" + day + "/a.md", "daily/2026-12-09.md"} {
		if err := f.Write(ctx, &Note{Path: p, Body: "内容"}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.ListByDay(ctx, day)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, d := range got {
		paths = append(paths, d.Path)
	}
	want := []string{"daily/2026-12-08.md", "daily/2026-12-08/a.md", "daily/2026-12-08/b.md"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("ListByDay = %v, want %v", paths, want)
	}
	if _, err := f.ListByDay(ctx, "2026/12/08"); err == nil {
		t.Fatal("invalid day accepted")
	}
}

func TestFilterTagsAndProject(t *testing.T) {
	fm := Frontmatter{Tags: []string{"Personal", "咖啡"}, Project: "canmao"}
	if !(Filter{Tags: []string{"personal"}, Project: "CANMAO"}).Match(fm) {
		t.Fatal("case-insensitive tag/project filter failed")
	}
	if (Filter{Tags: []string{"personal", "工作"}}).Match(fm) {
		t.Fatal("tags must all match")
	}
	if (Filter{Project: "other"}).Match(fm) {
		t.Fatal("wrong project matched")
	}
}
