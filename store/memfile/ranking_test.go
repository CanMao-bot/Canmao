package memfile

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 本文件是检索排序的回归基线：语料在 testdata/ranking/，全部为合成的
// 中文技术笔记（不包含任何真实笔记内容）。每条查询都断言“目标文档必须排在
// 前 N 名”，并额外断言 top1 的分数严格大于 top5 —— 后者用于锁定
// “融合后分数塌成常数、排名退化成路径序”这一回归。
type rankingCase struct {
	query string
	want  string // 期望出现在前列的文档路径
	topN  int    // 目标文档允许的最差名次
	why   string
}

const rankingCorpus = "testdata/ranking"

// rankingQueries 覆盖：标题与正文用词不同、仅元信息命中、含代码块、
// 中英混排、被 superseded/invalid 干扰、以及长文噪声。
func rankingQueries() []rankingCase {
	return []rankingCase{
		{query: "分片上传 断点续传 校验", want: "notes/object-storage-upload.md", topN: 2},
		{query: "滚动发布 卡住 就绪探针", want: "notes/k8s-rollout-stuck.md", topN: 2},
		{query: "时钟漂移 跨机房 校准", want: "wiki/clock-drift.md", topN: 2},
		// 正文刻意不提查询词，只有 name/description 命中：验证元信息字段加权。
		{query: "WAL 写入 锁 等待", want: "notes/sqlite-wal-lock.md", topN: 2},
		{query: "日志脱敏 正则 泄漏", want: "notes/log-masking.md", topN: 2},
		{query: "打包体积 副作用 按需加载", want: "notes/frontend-bundle-size.md", topN: 2},
		{query: "连接池 耗尽 泄漏", want: "notes/db-connection-pool.md", topN: 2},
	}
}

// copyRankingCorpus 把只读的测试语料复制到临时目录：
// 排序用例、status 用例、失效索引用例都会改文件，不能动 testdata 本体。
func copyRankingCorpus(t *testing.T) *FS {
	t.Helper()
	dst := t.TempDir()
	src := rankingCorpus
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatalf("复制排序语料: %v", err)
	}
	f, ferr := New(dst)
	if ferr != nil {
		t.Fatalf("打开语料目录: %v", ferr)
	}
	return f
}

func newRankingSearcher(t *testing.T, f *FS, vec Vectorizer) (*HybridSearcher, *bytes.Buffer) {
	t.Helper()
	h := NewHybridSearcher(f, vec)
	buf := &bytes.Buffer{}
	h.SetLogger(log.New(buf, "", 0))
	return h, buf
}

func rankOf(hits []Hit, path string) int {
	for i, h := range hits {
		if h.Path == path {
			return i + 1
		}
	}
	return 0
}

func TestRankingBaseline(t *testing.T) {
	f := copyRankingCorpus(t)
	h, _ := newRankingSearcher(t, f, nil)
	ctx := context.Background()
	docs, err := f.List(ctx)
	if err != nil {
		t.Fatalf("列目录: %v", err)
	}
	if len(docs) < 20 {
		t.Fatalf("排序语料至少 20 篇，实际 %d 篇", len(docs))
	}
	for _, tc := range rankingQueries() {
		hits, serr := h.Search(ctx, tc.query, SearchOptions{MaxResults: 10})
		if serr != nil {
			t.Fatalf("查询 %q: %v", tc.query, serr)
		}
		rank := rankOf(hits, tc.want)
		if rank == 0 || rank > tc.topN {
			t.Fatalf("查询 %q: %s 名次 = %d（要求 ≤%d）；实际顺序 %v",
				tc.query, tc.want, rank, tc.topN, hitPathsInOrder(hits))
		}
		// 区分度：top1 必须严格高于 top5，防止分数再次塌成常数。
		if len(hits) < 5 {
			t.Fatalf("查询 %q 只返回 %d 条，无法检查区分度", tc.query, len(hits))
		}
		if hits[0].Score <= hits[4].Score {
			t.Fatalf("查询 %q 分数没有区分度: top1=%.6f top5=%.6f",
				tc.query, hits[0].Score, hits[4].Score)
		}
		for i := 1; i < len(hits); i++ {
			if hits[i].Score > hits[i-1].Score {
				t.Fatalf("查询 %q 结果未按分数降序: %v", tc.query, hitScores(hits))
			}
		}
	}
}

// TestRankingBaselineIgnoresNoisyVectorChannel 是本轮修复的针对性回归：
// 用一个与查询无关、但分数有起伏的向量通道（模拟退化/不适配的 embedding），
// 断言它不能把 BM25 认定的头名挤下去。
func TestRankingBaselineIgnoresNoisyVectorChannel(t *testing.T) {
	f := copyRankingCorpus(t)
	h, _ := newRankingSearcher(t, f, noisyVectorizer{})
	ctx := context.Background()
	for _, tc := range rankingQueries() {
		hits, err := h.Search(ctx, tc.query, SearchOptions{MaxResults: 10})
		if err != nil {
			t.Fatalf("查询 %q: %v", tc.query, err)
		}
		if rank := rankOf(hits, tc.want); rank == 0 || rank > tc.topN {
			t.Fatalf("噪声向量通道下查询 %q: %s 名次 = %d（要求 ≤%d）；实际顺序 %v",
				tc.query, tc.want, rank, tc.topN, hitPathsInOrder(hits))
		}
	}
}

// noisyVectorizer 与查询无关：只按文本哈希填几个维度，方向随机。
// 它的余弦分有起伏（因此不会被当成“完全持平”而丢票权），但排序与主题无关。
type noisyVectorizer struct{}

func (noisyVectorizer) ModelKey() string { return "noisy-v1" }

func (noisyVectorizer) Embed(_ context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i, text := range texts {
		v := make([]float64, 16)
		h := uint32(2166136261)
		for _, r := range text {
			h ^= uint32(r)
			h *= 16777619
		}
		for d := 0; d < 16; d++ {
			h ^= h << 13
			h ^= h >> 17
			h ^= h << 5
			v[d] = float64(h%1000) / 1000
		}
		out[i] = v
	}
	return out, nil
}

func hitPathsInOrder(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Path)
	}
	return out
}

func hitScores(hits []Hit) []float64 {
	out := make([]float64, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Score)
	}
	return out
}

// TestStatusFilterOnlyTouchesFrontmatter 复刻“探针写坏”的那条用例：
// 只把 frontmatter 的 status 改成 superseded，正文一个字节不动。
// 默认检索必须查不到，Status=["all"] 必须查得到。
func TestStatusFilterOnlyTouchesFrontmatter(t *testing.T) {
	f := copyRankingCorpus(t)
	h, _ := newRankingSearcher(t, f, nil)
	ctx := context.Background()
	const target = "notes/log-masking.md"
	const query = "日志脱敏 正则 泄漏"

	hits, err := h.Search(ctx, query, SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) == 0 {
		t.Fatalf("前置条件不成立：%s 本来就没被命中", target)
	}
	before, err := f.Read(ctx, target)
	if err != nil {
		t.Fatal(err)
	}

	abs := filepath.Join(f.Root(), filepath.FromSlash(target))
	raw, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.HasPrefix(text, "---\n") {
		t.Fatalf("语料应带 frontmatter: %q", text[:20])
	}
	// 只插入一行 frontmatter，正文保持字节不变。
	rewritten := "---\nstatus: superseded\n" + text[len("---\n"):]
	if err := os.WriteFile(abs, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := f.Read(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if after.Body != before.Body {
		t.Fatalf("正文被改动了：before=%q after=%q", before.Body, after.Body)
	}
	if after.Frontmatter.EffectiveStatus() != StatusSuperseded {
		t.Fatalf("status 未生效: %q", after.Frontmatter.Status)
	}

	hits, err = h.Search(ctx, query, SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) != 0 {
		t.Fatalf("superseded 文档仍出现在默认检索里: %v", hitPathsInOrder(hits))
	}
	hits, err = h.Search(ctx, query, SearchOptions{MaxResults: 10, Filter: Filter{Status: []string{"all"}}})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) == 0 {
		t.Fatalf("Status=all 时应当能查到 %s: %v", target, hitPathsInOrder(hits))
	}
}

// TestStaleHitDroppedWithWarn 先证明“它本来会被命中”，再让索引与文件失配，
// 断言结果里没有它、且记录到包含该路径的 WARN。
func TestStaleHitDroppedWithWarn(t *testing.T) {
	f := copyRankingCorpus(t)
	h, logs := newRankingSearcher(t, f, nil)
	ctx := context.Background()
	const target = "notes/object-storage-upload.md"
	const query = "分片上传 断点续传 校验"

	hits, err := h.Search(ctx, query, SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) == 0 {
		t.Fatalf("前置条件不成立：%s 本来就没被命中", target)
	}
	abs := filepath.Join(f.Root(), filepath.FromSlash(target))
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}

	// ① 陈旧索引路径：跳过刷新，缓存里仍有它的切块，必须被二次校验剔除并 WARN。
	logs.Reset()
	hits, err = h.Search(ctx, query, SearchOptions{MaxResults: 10, SkipRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) != 0 {
		t.Fatalf("陈旧索引里的已删文件仍被返回: %v", hitPathsInOrder(hits))
	}
	if logs.Len() == 0 {
		t.Fatal("剔除失效结果时没有写 WARN")
	}
	warn := logs.String()
	if !strings.Contains(warn, target) || !strings.Contains(warn, "失效") {
		t.Fatalf("WARN 未包含路径或失效原因: %s", warn)
	}

	// ② 正常路径：刷新索引后文档直接消失，不会返回不存在的路径。
	logs.Reset()
	hits, err = h.Search(ctx, query, SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) != 0 {
		t.Fatalf("已删除文件仍被返回: %v", hitPathsInOrder(hits))
	}
}

// TestStaleOutOfRangeLinesDroppedWithWarn 行号越界：文件被截短后，
// 索引里的旧行号区间失效，必须剔除并 WARN。
func TestStaleOutOfRangeLinesDroppedWithWarn(t *testing.T) {
	f := copyRankingCorpus(t)
	h, logs := newRankingSearcher(t, f, nil)
	ctx := context.Background()
	const target = "wiki/clock-drift.md"
	const query = "时钟漂移 跨机房 校准"

	hits, err := h.Search(ctx, query, SearchOptions{MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	rank := rankOf(hits, target)
	if rank == 0 {
		t.Fatalf("前置条件不成立：%s 本来就没被命中", target)
	}
	// 记下原命中区间，后面用来确认它确实越界。
	var startLine, endLine int
	for _, hit := range hits {
		if hit.Path == target {
			startLine, endLine = hit.StartLine, hit.EndLine
			break
		}
	}

	abs := filepath.Join(f.Root(), filepath.FromSlash(target))
	if err := os.WriteFile(abs, []byte("---\nstatus: active\n---\n# 只剩一行\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	hits, err = h.Search(ctx, query, SearchOptions{MaxResults: 10, SkipRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(hits, target) != 0 {
		t.Fatalf("行号越界的陈旧条目仍被返回: %v", hitPathsInOrder(hits))
	}
	warn := logs.String()
	if !strings.Contains(warn, target) || !strings.Contains(warn, "行号区间越界") {
		t.Fatalf("WARN 未包含路径或越界原因（原区间 %d-%d）: %s", startLine, endLine, warn)
	}
}