package memory

import (
	"context"
	"crypto/sha256"
	"fmt"

	memfile "gobot/store/memfile"
)

// EmbedderVectorizer 把现有的 Embedder 适配成 memfile.Vectorizer。
// 模型标识沿用（BaseURL + 模型名）的哈希：换模型即视为不同缓存，绝不混用维度。
type EmbedderVectorizer struct {
	embedder *Embedder
	model    string
}

var _ memfile.Vectorizer = (*EmbedderVectorizer)(nil)

// NewEmbedderVectorizer 在未配置（或显式传入 nil）时返回 nil，
// 调用方应据此关闭向量通道，只走 BM25。
func NewEmbedderVectorizer(e *Embedder) *EmbedderVectorizer {
	if e == nil || !e.Configured() {
		return nil
	}
	return &EmbedderVectorizer{
		embedder: e,
		model:    fmt.Sprintf("%x", sha256.Sum256([]byte(e.cfg.BaseURL+"\n"+e.cfg.Model))),
	}
}

func (v *EmbedderVectorizer) ModelKey() string {
	if v == nil {
		return ""
	}
	return v.model
}

// Embed 逐条调用现有 Embedder；任何一条失败都返回错误，由检索层降级为 BM25。
func (v *EmbedderVectorizer) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	if v == nil || v.embedder == nil {
		return nil, fmt.Errorf("未配置向量服务")
	}
	out := make([][]float64, 0, len(texts))
	for _, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vec, err := v.embedder.Embed(ctx, text)
		if err != nil {
			return nil, err
		}
		out = append(out, vec)
	}
	return out, nil
}
