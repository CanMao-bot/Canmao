package memfile

import (
	"context"
	"errors"
	"fmt"
)

// ErrNoSearcher 表示还没有挂检索器（文件层可以先独立使用）。
var ErrNoSearcher = errors.New("memfile: 未配置检索器")

// SearchOptions 是检索参数。MinScore 默认 0，表示不额外抬高门槛；
// Status 为空只返回 active，传 "all" 或 "*" 可查全部（含 superseded/invalid）。
//
// score 是“通道内归一化后再按通道可信度加权”的融合分（见 FuseChannels）：
// 单条候选的分数落在 [0, 通道数) 之间，同一查询内可比，跨查询不可比。
// 它表达的是“相对置信度”，不是概率，也不是某一路的原始分。
type SearchOptions struct {
	Filter
	MaxResults  int
	MinScore    float64
	SkipRefresh bool // 跳过 mtime 刷新，直接用已有索引（用于诊断/离线快照）
}

// Hit 是一条统一的检索结果：路径 + 行号区间 + 摘要 + 分数 + 元信息。
type Hit struct {
	Path        string
	StartLine   int
	EndLine     int
	Snippet     string
	Score       float64
	Frontmatter Frontmatter
	Origins     []string // "bm25" / "vector"
}

// Searcher 是文件层检索接口；第 2 件（B2b）提供 BM25+向量的实现。
type Searcher interface {
	Search(ctx context.Context, query string, opts SearchOptions) ([]Hit, error)
}

// SetSearcher 挂载检索器（可在启动时注入 HybridSearcher）。
func (f *FS) SetSearcher(s Searcher) {
	f.mu.Lock()
	f.searcher = s
	f.mu.Unlock()
}

// Search 委托给已挂载的检索器。
func (f *FS) Search(ctx context.Context, query string, opts SearchOptions) ([]Hit, error) {
	f.mu.Lock()
	s := f.searcher
	f.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("%w: 请先 SetSearcher", ErrNoSearcher)
	}
	return s.Search(ctx, query, opts)
}
