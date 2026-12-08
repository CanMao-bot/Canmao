package memfile

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
)

// Vectorizer 是可注入的向量化接口。生产环境用 services/memory 里现有的
// Embedder 适配；测试注入确定性的假实现，绝不联网。
type Vectorizer interface {
	Embed(ctx context.Context, texts []string) ([][]float64, error)
	// ModelKey 用于隔离不同模型/维度的缓存，换模型即失效。
	ModelKey() string
}

const vectorCacheVersion = 1

type vectorCache struct {
	Version int                  `json:"version"`
	Model   string               `json:"model"`
	Dim     int                  `json:"dim"`
	Vectors map[string][]float64 `json:"vectors"`
}

func (f *FS) vectorCachePath() string {
	return filepath.Join(f.root, "index", "vectors.json")
}

func (f *FS) loadVectorCache() (*vectorCache, error) {
	data, err := os.ReadFile(f.vectorCachePath())
	if err != nil {
		return nil, err
	}
	var c vectorCache
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("解析向量缓存: %w", err)
	}
	return &c, nil
}

func (f *FS) saveVectorCache(c *vectorCache) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return f.atomicWrite("index/vectors.json", data)
}

// cosine 与 services/memory.CosineSimilarity 语义一致：维度不符或非有限值返回 0。
func cosine(a, b []float64) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		if math.IsNaN(a[i]) || math.IsInf(a[i], 0) || math.IsNaN(b[i]) || math.IsInf(b[i], 0) {
			return 0
		}
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	score := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return 0
	}
	return math.Max(-1, math.Min(1, score))
}
