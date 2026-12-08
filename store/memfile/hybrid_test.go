package memfile

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type seedNote struct {
	path string
	fm   Frontmatter
	body string
}

func seedCorpus(t *testing.T, f *FS) {
	t.Helper()
	ctx := context.Background()
	var long strings.Builder
	long.WriteString("# 长笔记\n\n")
	for i := 1; i <= 30; i++ {
		long.WriteString("第")
		long.WriteString(strings.Repeat("长", (i%3)+1))
		long.WriteString("行 长文内容 记录\n\n")
	}
	notes := []seedNote{
		{path: "digest/personal/coffee.md", fm: Frontmatter{Tags: []string{"personal", "饮食"}, Project: "canmao"},
			body: "# 咖啡\n\n咖啡续命。咖啡每天两杯，咖啡不加糖，只喝咖啡。"},
		{path: "daily/2026-12-08/coffee-shop.md", fm: Frontmatter{Project: "life"},
			body: "# 咖啡店\n\n楼下咖啡店开业，咖啡买一送一。"},
		{path: "digest/personal/python.md", fm: Frontmatter{Tags: []string{"tech"}, Project: "canmao"},
			body: "# Python\n\nPython 并发控制与 asyncio 实践。"},
		{path: "daily/2026-12-08/python-gil.md", fm: Frontmatter{Project: "canmao"},
			body: "# 并发\n\nGIL 让 Python 并发受限。"},
		{path: "digest/wiki/astronomy.md", fm: Frontmatter{Tags: []string{"wiki"}},
			body: "# 天文\n\n行星轨道计算，开普勒定律。"},
		{path: "digest/personal/coffee-old.md", fm: Frontmatter{Status: StatusSuperseded, SupersededBy: "digest/personal/coffee.md", Tags: []string{"饮食"}},
			body: "# 旧咖啡偏好\n\n以前喝咖啡要加糖。"},
		{path: "digest/personal/coffee-bad.md", fm: Frontmatter{Status: StatusInvalid},
			body: "# 错误咖啡\n\n这条咖啡记录有误。"},
		{path: "daily/2026-12-08/coffee-emotion.md",
			body: "# 咖啡与情绪\n\n咖啡让人清醒，情绪更稳定。"},
		{path: "daily/2026-12-08/zeta.md",
			body: "# 代号\n\nzeta-999 是内部项目代号。"},
		{path: "daily/2026-12-08/long.md", body: long.String()},
		{path: "digest/wiki/memory-layer.md",
			body: "# 记忆\n\n文件型记忆层设计说明。"},
		{path: "daily/2026-12-08/filler-01.md", body: "# 周末\n\n买菜与打扫房间。"},
		{path: "daily/2026-12-08/filler-02.md", body: "# 电影\n\n周六看了一场老电影。"},
		{path: "daily/2026-12-08/filler-03.md", body: "# 散步\n\n晚饭后沿河边散步。"},
		{path: "daily/2026-12-08/filler-04.md", body: "# 账单\n\n本月电费账单已缴清。"},
		{path: "daily/2026-12-08/filler-05.md", body: "# 修灯\n\n客厅的台灯换了个灯泡。"},
		{path: "daily/2026-12-08/filler-06.md", body: "# 旅行\n\n计划去附近的山里住两晚。"},
		{path: "daily/2026-12-08/filler-07.md", body: "# 读书\n\n读完一本讲海洋生物的书。"},
		{path: "daily/2026-12-08/filler-08.md", body: "# 睡眠\n\n最近睡得比前段时间好。"},
		{path: "daily/2026-12-08/filler-09.md", body: "# 记账\n\n把上个月的开销整理成表格。"},
	}
	for _, n := range notes {
		if err := f.Write(ctx, &Note{Path: n.path, Frontmatter: n.fm, Body: n.body}); err != nil {
			t.Fatalf("seed %s: %v", n.path, err)
		}
	}
}

type fakeTopic struct {
	words []string
	vec   []float64
}

type fakeVectorizer struct {
	model  string
	topics []fakeTopic
}

func (f *fakeVectorizer) ModelKey() string { return f.model }

func (f *fakeVectorizer) Embed(_ context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i, text := range texts {
		lower := strings.ToLower(text)
		vec := make([]float64, len(f.topics))
		for ti, topic := range f.topics {
			for _, w := range topic.words {
				if strings.Contains(lower, strings.ToLower(w)) {
					vec[ti] = 1
					break
				}
			}
		}
		out[i] = vec
	}
	return out, nil
}

func newFakeVectorizer() *fakeVectorizer {
	return &fakeVectorizer{model: "fake-v1", topics: []fakeTopic{
		{words: []string{"咖啡"}, vec: []float64{1, 0, 0, 0}},
		{words: []string{"python", "并发"}, vec: []float64{0, 1, 0, 0}},
		{words: []string{"天文", "行星", "astronomy"}, vec: []float64{0, 0, 1, 0}},
		{words: []string{"情绪", "安慰"}, vec: []float64{0, 0, 0, 1}},
	}}
}

func newHybridFixture(t *testing.T, vec Vectorizer) (*FS, *HybridSearcher, *bytes.Buffer) {
	t.Helper()
	f := newTestFS(t)
	seedCorpus(t, f)
	h := NewHybridSearcher(f, vec)
	buf := &bytes.Buffer{}
	h.SetLogger(log.New(buf, "", 0))
	return f, h, buf
}

func hitPaths(hits []Hit) map[string]bool {
	out := map[string]bool{}
	for _, h := range hits {
		out[h.Path] = true
	}
	return out
}

func TestBM25ChineseOrderingAndStatusFiltering(t *testing.T) {
	f, h, _ := newHybridFixture(t, nil)
	ctx := context.Background()
	docs, err := f.List(ctx)
	if err != nil || len(docs) != 20 {
		t.Fatalf("corpus size = %d, %v", len(docs), err)
	}
	hits, err := h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("no hits for 咖啡")
	}
	if hits[0].Path != "digest/personal/coffee.md" {
		t.Fatalf("top hit = %s, want digest/personal/coffee.md", hits[0].Path)
	}
	for i := 1; i < len(hits); i++ {
		if hits[i].Score > hits[i-1].Score {
			t.Fatalf("score order broken at %d: %#v", i, hits)
		}
	}
	paths := hitPaths(hits)
	if paths["digest/personal/coffee-old.md"] || paths["digest/personal/coffee-bad.md"] {
		t.Fatalf("superseded/invalid note leaked into default search: %v", paths)
	}
	for _, hit := range hits {
		if !strings.Contains(hit.Snippet, "咖啡") {
			t.Fatalf("snippet missing query term: %#v", hit)
		}
		if hit.StartLine < 1 || hit.EndLine < hit.StartLine {
			t.Fatalf("invalid line range: %#v", hit)
		}
	}
}

func TestChineseQueryHitsWithoutSegmentation(t *testing.T) {
	_, h, _ := newHybridFixture(t, nil)
	hits, err := h.Search(context.Background(), "记忆层", SearchOptions{MaxResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !hitPaths(hits)["digest/wiki/memory-layer.md"] {
		t.Fatalf("记忆层 did not hit 文件型记忆层: %#v", hits)
	}
}

func TestMixedChineseEnglishQuery(t *testing.T) {
	_, h, _ := newHybridFixture(t, nil)
	hits, err := h.Search(context.Background(), "Python 并发", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	paths := hitPaths(hits)
	if !paths["digest/personal/python.md"] || !paths["daily/2026-12-08/python-gil.md"] {
		t.Fatalf("mixed query missed notes: %#v", hits)
	}
}

func TestVectorOnlyRecallViaRRF(t *testing.T) {
	_, h, _ := newHybridFixture(t, newFakeVectorizer())
	hits, err := h.Search(context.Background(), "astronomy", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	var found *Hit
	for i := range hits {
		if hits[i].Path == "digest/wiki/astronomy.md" {
			found = &hits[i]
		}
	}
	if found == nil {
		t.Fatalf("vector-only hit missing: %#v", hits)
	}
	if len(found.Origins) != 1 || found.Origins[0] != "vector" {
		t.Fatalf("origins = %v, want [vector] (BM25 should have no lexical match)", found.Origins)
	}
}

func TestBM25OnlyRecallViaRRF(t *testing.T) {
	_, h, _ := newHybridFixture(t, newFakeVectorizer())
	hits, err := h.Search(context.Background(), "zeta-999", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	var found *Hit
	for i := range hits {
		if hits[i].Path == "daily/2026-12-08/zeta.md" {
			found = &hits[i]
		}
	}
	if found == nil {
		t.Fatalf("bm25-only hit missing: %#v", hits)
	}
	if len(found.Origins) != 1 || found.Origins[0] != "bm25" {
		t.Fatalf("origins = %v, want [bm25]", found.Origins)
	}
}

func TestRRFMergesBothChannels(t *testing.T) {
	_, h, _ := newHybridFixture(t, newFakeVectorizer())
	hits, err := h.Search(context.Background(), "咖啡", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.Path != "digest/personal/coffee.md" {
			continue
		}
		hasBM25, hasVec := false, false
		for _, o := range hit.Origins {
			hasBM25 = hasBM25 || o == "bm25"
			hasVec = hasVec || o == "vector"
		}
		if !hasBM25 || !hasVec {
			t.Fatalf("RRF did not merge origins: %#v", hit)
		}
		return
	}
	t.Fatalf("coffee.md missing from fused results: %#v", hits)
}

func TestStaleIndexEntriesAreDroppedWithWarn(t *testing.T) {
	f, h, logs := newHybridFixture(t, nil)
	ctx := context.Background()
	if hits, err := h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10}); err != nil || len(hits) == 0 {
		t.Fatalf("initial search failed: %v", err)
	}
	coffee := filepath.Join(f.Root(), "digest", "personal", "coffee.md")
	if err := os.Remove(coffee); err != nil {
		t.Fatal(err)
	}
	hits, err := h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if hitPaths(hits)["digest/personal/coffee.md"] {
		t.Fatalf("deleted file still returned: %#v", hits)
	}

	shop := filepath.Join(f.Root(), "daily", "2026-12-08", "coffee-shop.md")
	if err := os.Remove(shop); err != nil {
		t.Fatal(err)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, SkipRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if hitPaths(hits)["daily/2026-12-08/coffee-shop.md"] {
		t.Fatalf("stale index entry for deleted file returned: %#v", hits)
	}
	if !strings.Contains(logs.String(), "coffee-shop.md") || !strings.Contains(logs.String(), "失效") {
		t.Fatalf("missing WARN for stale path: %s", logs.String())
	}

	longPath := filepath.Join(f.Root(), "daily", "2026-12-08", "long.md")
	if err := os.WriteFile(longPath, []byte("---\nstatus: active\n---\n# 长笔记\n\n只剩一行。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hits, err = h.Search(ctx, "长文", SearchOptions{MaxResults: 10, SkipRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if hitPaths(hits)["daily/2026-12-08/long.md"] {
		t.Fatalf("out-of-range stale entry returned: %#v", hits)
	}
	if !strings.Contains(logs.String(), "long.md") || !strings.Contains(logs.String(), "行号区间越界") {
		t.Fatalf("missing WARN for out-of-range: %s", logs.String())
	}
}

func TestSearchFiltersAndLimits(t *testing.T) {
	_, h, _ := newHybridFixture(t, nil)
	ctx := context.Background()

	hits, err := h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, Filter: Filter{Project: "canmao"}})
	if err != nil || len(hits) != 1 || hits[0].Path != "digest/personal/coffee.md" {
		t.Fatalf("project filter = %#v, %v", hits, err)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, Filter: Filter{Status: []string{StatusSuperseded}}})
	if err != nil || len(hits) != 1 || hits[0].Path != "digest/personal/coffee-old.md" {
		t.Fatalf("superseded filter = %#v, %v", hits, err)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, Filter: Filter{Status: []string{"all"}}})
	if err != nil {
		t.Fatal(err)
	}
	paths := hitPaths(hits)
	if !paths["digest/personal/coffee-old.md"] || !paths["digest/personal/coffee-bad.md"] {
		t.Fatalf("status=all should include superseded/invalid: %v", paths)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, Filter: Filter{Tags: []string{"饮食"}}})
	if err != nil || len(hits) != 1 || hits[0].Path != "digest/personal/coffee.md" {
		t.Fatalf("tag filter = %#v, %v", hits, err)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 1})
	if err != nil || len(hits) != 1 {
		t.Fatalf("max_results = %d, %v", len(hits), err)
	}
	hits, err = h.Search(ctx, "咖啡", SearchOptions{MaxResults: 10, MinScore: 1})
	if err != nil || len(hits) != 0 {
		t.Fatalf("min_score should filter everything: %#v, %v", hits, err)
	}
	hits, err = h.Search(ctx, "   ", SearchOptions{MaxResults: 10})
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty query = %#v, %v", hits, err)
	}
}

func TestFSSearchDelegatesAndRequiresSearcher(t *testing.T) {
	f, h, _ := newHybridFixture(t, nil)
	ctx := context.Background()
	if _, err := f.Search(ctx, "咖啡", SearchOptions{}); !errors.Is(err, ErrNoSearcher) {
		t.Fatalf("unattached FS should return ErrNoSearcher, got %v", err)
	}
	f.SetSearcher(h)
	hits, err := f.Search(ctx, "咖啡", SearchOptions{MaxResults: 2})
	if err != nil || len(hits) == 0 {
		t.Fatalf("delegated search = %#v, %v", hits, err)
	}
}
