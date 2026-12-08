package memfile

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// IndexVersion 变化时缓存整体重建，避免读到旧结构。
const IndexVersion = 3

// metaFieldBoost 是 frontmatter 元信息（name/description/tags）的字段权重。
// 取 2.0 的理由：元信息是作者自己写的一句话摘要，命中等价于正文一次完整命中
// （单次出现饱和后 ≈1），但不参与正文的长度归一化 —— 元信息本来就短，
// 不该因为“正文很长”被稀释。2.0 让 name/description 命中略高于普通正文命中，
// 又不至于压过一次真正的正文匹配。
const metaFieldBoost = 2.0

const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// FileState 是 mtime 失效判定的依据（mtime + 大小）。
type FileState struct {
	Size        int64 `json:"size"`
	ModUnixNano int64 `json:"mod_unix_nano"`
}

// IndexedChunk 是落盘索引里的一段正文。保留元信息是为了检索时不再读文件。
type IndexedChunk struct {
	Path      string         `json:"path"`
	StartLine int            `json:"start_line"`
	EndLine   int            `json:"end_line"`
	Heading   string         `json:"heading,omitempty"`
	Length    int            `json:"length"`
	TF        map[string]int `json:"tf"`
	// Meta 是 frontmatter 元信息（name/description/tags）的词频，单独计分：
	// 它不参与正文长度归一化，命中权重由 metaFieldBoost 决定。
	Meta        map[string]int `json:"meta,omitempty"`
	Hash        string         `json:"hash"` // 切块正文哈希，用于向量缓存失效
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Project     string         `json:"project,omitempty"`
	Scope       string         `json:"scope,omitempty"`
	Importance  int            `json:"importance,omitempty"`
	Status      string         `json:"status,omitempty"`
}

// IndexData 是 <root>/index/bm25.json 的内容，纯 JSON，方便人排查。
type IndexData struct {
	Version int                  `json:"version"`
	Root    string               `json:"root"`
	BuiltAt string               `json:"built_at"`
	Files   map[string]FileState `json:"files"`
	Chunks  []IndexedChunk       `json:"chunks"`
}

func (f *FS) indexPath() string {
	return filepath.Join(f.root, "index", "bm25.json")
}

func (f *FS) loadIndexData() (*IndexData, error) {
	data, err := os.ReadFile(f.indexPath())
	if err != nil {
		return nil, err
	}
	var idx IndexData
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("解析索引缓存: %w", err)
	}
	return &idx, nil
}

func (f *FS) saveIndexData(idx *IndexData) error {
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return f.atomicWrite("index/bm25.json", data)
}

func (f *FS) buildChunks(rel, raw string) []IndexedChunk {
	doc := ParseDocument(rel, raw)
	fm := doc.Frontmatter
	out := make([]IndexedChunk, 0, 8)
	for _, c := range ChunkDocument(rel, raw) {
		tf := map[string]int{}
		length := 0
		for _, tok := range Tokenize(c.Text) {
			tf[tok]++
			length++
		}
		if length == 0 {
			continue
		}
		out = append(out, IndexedChunk{
			Path:        c.Path,
			StartLine:   c.StartLine,
			EndLine:     c.EndLine,
			Heading:     c.Heading,
			Length:      length,
			TF:          tf,
			Meta:        metaTokens(fm),
			Hash:        textHash(c.Text),
			Name:        fm.Name,
			Description: fm.Description,
			Tags:        fm.Tags,
			Project:     fm.Project,
			Scope:       fm.Scope,
			Importance:  fm.Importance,
			Status:      fm.EffectiveStatus(),
		})
	}
	return out
}

// RefreshIndex 按 mtime+大小增量刷新索引：未变文件复用已切块，
// 变更文件重新切块，消失文件直接丢弃。返回的 changed 表示是否写盘。
func (f *FS) RefreshIndex(ctx context.Context) (*IndexData, bool, error) {
	f.indexMu.Lock()
	defer f.indexMu.Unlock()

	old, oldErr := f.loadIndexData()
	if oldErr != nil && !os.IsNotExist(oldErr) {
		// 缓存坏了不影响使用：重建即可，只留一条 WARN 给日志。
		old = nil
	}
	if old != nil && (old.Version != IndexVersion || old.Root != f.root) {
		old = nil
	}
	idx := &IndexData{Version: IndexVersion, Root: f.root, Files: map[string]FileState{}}
	byPath := map[string][]IndexedChunk{}
	if old != nil {
		for _, c := range old.Chunks {
			byPath[c.Path] = append(byPath[c.Path], c)
		}
	}

	files, err := f.walkNotes()
	if err != nil {
		return nil, false, err
	}
	changed := old == nil || len(old.Files) != len(files)
	for _, nf := range files {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		info, ierr := os.Stat(nf.Abs)
		if ierr != nil {
			if os.IsNotExist(ierr) {
				changed = true
				continue
			}
			return nil, false, ierr
		}
		state := FileState{Size: info.Size(), ModUnixNano: info.ModTime().UnixNano()}
		idx.Files[nf.Rel] = state
		if old != nil {
			if oldState, ok := old.Files[nf.Rel]; ok && oldState == state && len(byPath[nf.Rel]) > 0 {
				continue
			}
		}
		data, rerr := os.ReadFile(nf.Abs)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				changed = true
				continue
			}
			return nil, false, rerr
		}
		byPath[nf.Rel] = f.buildChunks(nf.Rel, string(data))
		changed = true
	}
	for p := range byPath {
		if _, ok := idx.Files[p]; !ok {
			delete(byPath, p)
			changed = true
		}
	}
	for p := range idx.Files {
		chunks := byPath[p]
		sort.Slice(chunks, func(i, j int) bool {
			if chunks[i].StartLine == chunks[j].StartLine {
				return chunks[i].EndLine < chunks[j].EndLine
			}
			return chunks[i].StartLine < chunks[j].StartLine
		})
		idx.Chunks = append(idx.Chunks, chunks...)
	}
	sort.Slice(idx.Chunks, func(i, j int) bool {
		if idx.Chunks[i].Path == idx.Chunks[j].Path {
			return idx.Chunks[i].StartLine < idx.Chunks[j].StartLine
		}
		return idx.Chunks[i].Path < idx.Chunks[j].Path
	})
	if changed || old == nil {
		idx.BuiltAt = time.Now().Format(time.RFC3339)
		if err := f.saveIndexData(idx); err != nil {
			return idx, true, err
		}
	}
	return idx, changed, nil
}

type bm25Stats struct {
	df     map[string]int
	n      int
	avgLen float64
}

func buildBM25Stats(idx *IndexData) *bm25Stats {
	st := &bm25Stats{df: map[string]int{}, n: len(idx.Chunks)}
	total := 0
	for _, c := range idx.Chunks {
		total += c.Length
		for term := range c.TF {
			st.df[term]++
		}
		for term := range c.Meta {
			if c.TF[term] == 0 {
				st.df[term]++
			}
		}
	}
	if st.n > 0 {
		st.avgLen = float64(total) / float64(st.n)
	}
	if st.avgLen == 0 {
		st.avgLen = 1
	}
	return st
}

// coordFloor 是覆盖度因子的地板：至少命中一个查询词才可能被召回，
// 但只命中一两个词的切块不该和命中全部概念的切块同权。
// 保留 0.5 的地板是为了不让部分匹配彻底出局（记忆检索以召回为先）。
const coordFloor = 0.5

// score 计算近似 BM25F：
//   - 正文按标准 BM25（k1/b 用通用默认值，不对语料调参）；
//   - 元信息（name/description/tags）单独计分：饱和小、不做长度归一化，
//     由 metaFieldBoost 决定权重；
//   - 最后乘覆盖度因子，让“命中更多查询概念”的切块排在前面。
//
// 三处都是为了同一个目标：分数要能表达“命中了多少、命中得多准”，
// 而不只是“有没有命中”。
func (s *bm25Stats) score(tf, meta map[string]int, length int, terms []string) float64 {
	if s.n == 0 || length == 0 || len(terms) == 0 {
		return 0
	}
	var body, metaScore float64
	matched := 0
	for _, term := range terms {
		f := tf[term]
		m := meta[term]
		if f == 0 && m == 0 {
			continue
		}
		matched++
		df := s.df[term]
		idf := math.Log(1 + (float64(s.n)-float64(df)+0.5)/(float64(df)+0.5))
		if f > 0 {
			denom := float64(f) + bm25K1*(1-bm25B+bm25B*float64(length)/s.avgLen)
			body += idf * float64(f) * (bm25K1 + 1) / denom
		}
		if m > 0 {
			metaScore += idf * float64(m) / (float64(m) + 1)
		}
	}
	coverage := float64(matched) / float64(len(terms))
	return (body + metaFieldBoost*metaScore) * (coordFloor + (1-coordFloor)*coverage)
}

// metaTokens 把作者写的元信息抽成独立字段的词频表。
// name/description/tags 是笔记里唯一的“人工摘要”，比正文更接近主题；
// 正文用词和标题用词常常不同，只靠正文会让“标题命中、正文换词”的笔记沉底。
func metaTokens(fm Frontmatter) map[string]int {
	var parts []string
	if strings.TrimSpace(fm.Name) != "" {
		parts = append(parts, fm.Name)
	}
	if strings.TrimSpace(fm.Description) != "" {
		parts = append(parts, fm.Description)
	}
	if len(fm.Tags) > 0 {
		parts = append(parts, strings.Join(fm.Tags, " "))
	}
	if len(parts) == 0 {
		return nil
	}
	out := map[string]int{}
	for _, tok := range Tokenize(strings.Join(parts, "\n")) {
		out[tok]++
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// chunkFrontmatter 把索引里的元信息还原成 Frontmatter，复用统一过滤逻辑。
func chunkFrontmatter(c IndexedChunk) Frontmatter {
	return Frontmatter{
		Name:        c.Name,
		Description: c.Description,
		Tags:        c.Tags,
		Project:     c.Project,
		Scope:       c.Scope,
		Importance:  c.Importance,
		Status:      c.Status,
	}
}

func chunkKey(path string, start, end int) string {
	return fmt.Sprintf("%s#%d-%d", path, start, end)
}

// textHash 让“同一行号区间但内容被改过”的切块拥有不同的缓存键，
// 避免复用旧向量。
func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum)[:12]
}

func sortHits(hits []Hit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			if hits[i].Path == hits[j].Path {
				return hits[i].StartLine < hits[j].StartLine
			}
			return hits[i].Path < hits[j].Path
		}
		return hits[i].Score > hits[j].Score
	})
}

func sortStrings(values []string) {
	sort.Slice(values, func(i, j int) bool { return strings.ToLower(values[i]) < strings.ToLower(values[j]) })
}
