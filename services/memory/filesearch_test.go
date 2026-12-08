package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEmbedderVectorizerUnconfiguredReturnsNil(t *testing.T) {
	if v := NewEmbedderVectorizer(nil); v != nil {
		t.Fatalf("nil embedder should disable vector channel, got %#v", v)
	}
	var v *EmbedderVectorizer
	if v.ModelKey() != "" {
		t.Fatal("nil vectorizer model key")
	}
	if _, err := v.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("nil vectorizer should error")
	}
}

func TestEmbedderVectorizerBatchesThroughExistingEmbedder(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": []interface{}{map[string]interface{}{"embedding": []float64{float64(len(req.Input)), 1}}},
		})
	}))
	defer server.Close()
	e := NewEmbedder(EmbeddingConfig{BaseURL: server.URL, APIKey: "test", Model: "embedding"})
	v := NewEmbedderVectorizer(e)
	if v == nil {
		t.Fatal("configured embedder rejected")
	}
	if v.ModelKey() == "" {
		t.Fatal("empty model key")
	}
	vecs, err := v.Embed(context.Background(), []string{"abc", "de"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 || vecs[0][0] != 3 || vecs[1][0] != 2 {
		t.Fatalf("batch = %#v", vecs)
	}
	if calls != 2 {
		t.Fatalf("expected one embedding call per text, got %d", calls)
	}
}

func TestEmbedderVectorizerPropagatesEmbeddingError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	e := NewEmbedder(EmbeddingConfig{BaseURL: server.URL, APIKey: "test", Model: "embedding"})
	v := NewEmbedderVectorizer(e)
	if _, err := v.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("embedding failure swallowed")
	}
}
