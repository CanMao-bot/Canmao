package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMaxIterationsDefaultsTo500(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("bot:\n  name: test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.MaxIterations != 500 {
		t.Fatalf("默认 max_iterations = %d, want 500", cfg.AI.MaxIterations)
	}
	example, err := LoadConfig(filepath.Join("..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if example.AI.MaxIterations != 500 {
		t.Fatalf("config.example max_iterations = %d, want 500", example.AI.MaxIterations)
	}
}
