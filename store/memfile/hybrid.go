package memfile

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
)

// HybridSearcher 做 BM25 + 向量双通道召回，再用通道内归一化加权融合，
// 最后对每条结果做“文件存在 / 行号有效”的二次校验。
type HybridSearcher struct {
	fs     *FS
	vec    Vectorizer
	logger *log.Logger
	mu     sync.Mutex
}

func NewHybridSearcher(fs *FS, vec Vectorizer) *HybridSearcher {
	return &HybridSearcher{fs: fs, vec: vec, logger: log.Default()}
}

// SetLogger 允许测试或上层注入日志器（WARN 会写到这里）。
func (h *HybridSearcher) SetLogger(l *log.Logger) {
	if l != nil {
		h.logger = l
	}
}

func (h *HybridSearcher) warn(format string, args ...interface{}) {
	h.logger.Printf("WARN memfile: "+format, args...)
}

func (h *HybridSearcher) loadIndex(ctx context.Context, skipRefresh bool) (*IndexData, error) {
	if skipRefresh {
		idx, err := h.fs.loadIndexData()
		if err == nil && idx.Version == IndexVersion && idx.Root == h.fs.root {
			return idx, nil
		}
	}
	idx, _, err := h.fs.RefreshIndex(ctx)
	if err != nil && idx != nil {
		// 索引缓存只是加速手段，写盘失败不应让检索整体失败。
		h.warn("索引缓存写盘失败，继续使用内存索引: %v", err)
		return idx, nil
	}
	return idx, err
}

func vectorKey(c IndexedChunk) string {
	return chunkKey(c.Path, c.StartLine, c.EndLine) + "#" + c.Hash
}

// Search 执行融合检索。任何索引失效的条目都会被剔除并记 WARN，
// 绝不让调用方拿到不存在的路径或越界行号。
func (h *HybridSearcher) Search(ctx context.Context, query string, opts SearchOptions) ([]Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if opts.MaxResults <= 0 {
		opts.MaxResults = 8
	}
	if opts.MaxResults > 50 {
		opts.MaxResults = 50
	}
	if opts.MinScore < 0 {
		opts.MinScore = 0
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	idx, err := h.loadIndex(ctx, opts.SkipRefresh)
	if err != nil {
		return nil, err
	}
	stats := buildBM25Stats(idx)
	terms := QueryTerms(query)
	topK := opts.MaxResults * 4
	if topK < 20 {
		topK = 20
	}
	if topK > 200 {
		topK = 200
	}
	bm25Hits := rankBM25(idx, stats, terms, opts.Filter, topK)
	vectorHits := h.rankVectors(ctx, idx, query, opts.Filter, topK)
	fused := FuseChannels(bm25Hits, vectorHits)
	return h.materialize(fused, opts), nil
}

func rankBM25(idx *IndexData, stats *bm25Stats, terms []string, filter Filter, limit int) []Hit {
	if len(terms) == 0 {
		return nil
	}
	var hits []Hit
	for _, c := range idx.Chunks {
		fm := chunkFrontmatter(c)
		if !filter.Match(fm) {
			continue
		}
		score := stats.score(c.TF, c.Meta, c.Length, terms)
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{
			Path:        c.Path,
			StartLine:   c.StartLine,
			EndLine:     c.EndLine,
			Score:       score,
			Frontmatter: fm,
			Origins:     []string{"bm25"},
		})
	}
	sortHits(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// rankVectors 懒索引切块向量并缓存到 index/vectors.json。
// 嵌入失败只降级为 BM25，不影响调用方；查询向量为空时直接跳过该通道。
func (h *HybridSearcher) rankVectors(ctx context.Context, idx *IndexData, query string, filter Filter, limit int) []Hit {
	if h.vec == nil || len(idx.Chunks) == 0 {
		return nil
	}
	model := h.vec.ModelKey()
	cache, err := h.fs.loadVectorCache()
	if err != nil || cache.Version != vectorCacheVersion || cache.Model != model {
		cache = &vectorCache{Version: vectorCacheVersion, Model: model, Vectors: map[string][]float64{}}
	}
	dirty := false
	allowed := map[string]bool{}
	var filtered []IndexedChunk
	for _, c := range idx.Chunks {
		if !filter.Match(chunkFrontmatter(c)) {
			continue
		}
		key := vectorKey(c)
		allowed[key] = true
		filtered = append(filtered, c)
	}
	for key := range cache.Vectors {
		if !allowed[key] {
			delete(cache.Vectors, key)
			dirty = true
		}
	}

	var missing []IndexedChunk
	for _, c := range filtered {
		if _, ok := cache.Vectors[vectorKey(c)]; !ok {
			missing = append(missing, c)
		}
	}
	const batchSize = 32
	lineCache := map[string][]string{}
	for start := 0; start < len(missing); start += batchSize {
		end := start + batchSize
		if end > len(missing) {
			end = len(missing)
		}
		var texts []string
		var batchChunks []IndexedChunk
		for _, c := range missing[start:end] {
			lines, ok := lineCache[c.Path]
			if !ok {
				_, absPath, aerr := h.fs.abs(c.Path)
				if aerr != nil {
					continue
				}
				data, rerr := os.ReadFile(absPath)
				if rerr != nil {
					continue
				}
				lines = splitFileLines(string(data))
				lineCache[c.Path] = lines
			}
			if c.StartLine < 1 || c.EndLine < c.StartLine || c.EndLine > len(lines) {
				continue
			}
			text := strings.Join(lines[c.StartLine-1:c.EndLine], "\n")
			if strings.TrimSpace(text) == "" {
				continue
			}
			texts = append(texts, text)
			batchChunks = append(batchChunks, c)
		}
		if len(texts) == 0 {
			continue
		}
		vecs, verr := h.vec.Embed(ctx, texts)
		if verr != nil {
			h.warn("向量通道跳过（嵌入失败）: %v", verr)
			if dirty {
				if serr := h.fs.saveVectorCache(cache); serr != nil {
					h.warn("保存向量缓存失败: %v", serr)
				}
			}
			return nil
		}
		if len(vecs) != len(texts) {
			h.warn("向量通道跳过（返回 %d 条，期望 %d 条）", len(vecs), len(texts))
			return nil
		}
		for i, v := range vecs {
			if len(v) == 0 {
				continue
			}
			if cache.Dim == 0 {
				cache.Dim = len(v)
			}
			if len(v) != cache.Dim {
				continue
			}
			c := batchChunks[i]
			cache.Vectors[vectorKey(c)] = v
			dirty = true
		}
	}
	if dirty {
		if serr := h.fs.saveVectorCache(cache); serr != nil {
			h.warn("保存向量缓存失败: %v", serr)
		}
	}

	qvecs, qerr := h.vec.Embed(ctx, []string{query})
	if qerr != nil {
		h.warn("向量通道跳过（查询嵌入失败）: %v", qerr)
		return nil
	}
	if len(qvecs) != 1 || len(qvecs[0]) == 0 {
		h.warn("向量通道跳过（查询向量为空）")
		return nil
	}
	qvec := qvecs[0]

	var hits []Hit
	for _, c := range filtered {
		vec := cache.Vectors[vectorKey(c)]
		if len(vec) == 0 {
			continue
		}
		sim := cosine(qvec, vec)
		if sim <= 0 {
			continue
		}
		hits = append(hits, Hit{
			Path:        c.Path,
			StartLine:   c.StartLine,
			EndLine:     c.EndLine,
			Score:       sim,
			Frontmatter: chunkFrontmatter(c),
			Origins:     []string{"vector"},
		})
	}
	sortHits(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// FuseChannels 把多路候选按“通道内归一化 + 通道可信度加权”合并成一路。
// 最终分数 = Σ_c weight_c × conf_c，其中：
//
//	conf_c   = 该通道内把分数 min-max 归一到 [0,1] 后的值，保持通道内名次不变，
//	           但保留名次之间的相对差距；
//	weight_c = 该通道分数的相对分散度 (s1-sN)/s1，一个分数几乎持平的通道
//	           等于没在区分，票权自然接近 0。
//
// 为什么不再用 RRF（k=60 的倒数名次）：
//   - k=60 时单通道第 1 名恒为 1/61≈0.0164，前 20 名全挤在 0.011~0.016 之间，
//     BM25 内部“37 分 vs 16 分”的强弱差距被抹平成千分位噪声；
//   - 两路等权求和，只要某条切块在另一路也出现过一次，1/(60+r1)+1/(60+r2)
//     就能超过另一路的真正第 1 名。实测中“0.0287 的不相关切块置顶”正是这样来的：
//     它在 BM25 排第 17、在退化向量通道排第 3，合并后反超 BM25 第 1。
//
// 归一化后融合保留了“两路都命中=双份票”的直觉，同时不会再让一个
// 几乎不区分的通道投票表决。分数范围仍在 [0, 通道数) 内，min_score 语义不变。
func FuseChannels(lists ...[]Hit) []Hit {
	type agg struct {
		hit     Hit
		score   float64
		origins map[string]bool
	}
	merged := map[string]*agg{}
	var order []string
	for _, list := range lists {
		if len(list) == 0 {
			continue
		}
		first := list[0].Score
		last := list[len(list)-1].Score
		if first <= 0 {
			continue
		}
		// span=0 表示这一路内部完全不分高低：票权为 0（单条候选除外）。
		span := first - last
		weight := 0.0
		if span > 0 {
			weight = span / first
		}
		if len(list) == 1 {
			weight = 1
		}
		for _, hit := range list {
			conf := 1.0
			if len(list) > 1 && span > 0 {
				conf = (hit.Score - last) / span
			}
			key := chunkKey(hit.Path, hit.StartLine, hit.EndLine)
			a, ok := merged[key]
			if !ok {
				a = &agg{hit: hit, origins: map[string]bool{}}
				merged[key] = a
				order = append(order, key)
			}
			a.score += weight * conf
			// 融合后分数已不是某一路的原始分，但保留“哪一路把它带进来”的痕迹。
			for _, o := range hit.Origins {
				a.origins[o] = true
			}
		}
	}
	out := make([]Hit, 0, len(order))
	for _, key := range order {
		a := merged[key]
		hit := a.hit
		hit.Score = a.score
		hit.Origins = hit.Origins[:0]
		for o := range a.origins {
			hit.Origins = append(hit.Origins, o)
		}
		sortStrings(hit.Origins)
		out = append(out, hit)
	}
	sortHits(out)
	return out
}

// materialize 对融合结果做二次校验并生成摘要：
// 文件不存在、路径非法、行号越界的一律剔除，并写 WARN 日志。
func (h *HybridSearcher) materialize(hits []Hit, opts SearchOptions) []Hit {
	out := make([]Hit, 0, len(hits))
	lineCache := map[string][]string{}
	for _, hit := range hits {
		if hit.Score < opts.MinScore {
			continue
		}
		lines, ok := lineCache[hit.Path]
		if !ok {
			clean, absPath, err := h.fs.abs(hit.Path)
			if err != nil {
				h.warn("剔除失效检索结果 path=%s lines=%d-%d: 路径非法: %v", hit.Path, hit.StartLine, hit.EndLine, err)
				continue
			}
			data, rerr := os.ReadFile(absPath)
			if rerr != nil {
				h.warn("剔除失效检索结果 path=%s lines=%d-%d: 文件已不存在或不可读: %v", clean, hit.StartLine, hit.EndLine, rerr)
				continue
			}
			lines = splitFileLines(string(data))
			lineCache[hit.Path] = lines
			// 元信息以磁盘上的当前文件为准（索引里的可能已过期）。
			if doc := ParseDocument(hit.Path, string(data)); doc.HasFrontmatter {
				hit.Frontmatter = doc.Frontmatter
			}
		}
		if hit.StartLine < 1 || hit.EndLine < hit.StartLine || hit.EndLine > len(lines) {
			h.warn("剔除失效检索结果 path=%s lines=%d-%d: 行号区间越界（文件共 %d 行）", hit.Path, hit.StartLine, hit.EndLine, len(lines))
			continue
		}
		snippet := strings.TrimSpace(strings.Join(lines[hit.StartLine-1:hit.EndLine], "\n"))
		hit.Snippet = truncateRunes(snippet, 400)
		out = append(out, hit)
		if len(out) >= opts.MaxResults {
			break
		}
	}
	return out
}

func splitFileLines(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	lines := strings.Split(raw, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
