package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUsageConfigDefaultsAndBounds(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
		rows  int64
		queue int
	}{
		{"ai: {}\n", true, 0, 0},
		{"ai:\n  usage_max_rows: 1000\n  usage_queue_size: 8\n", true, 1000, 8},
		{"ai:\n  usage_max_rows: -1\n", false, 0, 0},
		{"ai:\n  usage_queue_size: -1\n", false, 0, 0},
	} {
		path := filepath.Join(t.TempDir(), "usage-config.yaml")
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if (err == nil) != tc.valid {
			t.Fatalf("valid=%v err=%v", tc.valid, err)
		}
		if tc.valid && (cfg.AI.UsageMaxRows != tc.rows || cfg.AI.UsageQueueSize != tc.queue) {
			t.Fatalf("usage settings=%+v", cfg.AI)
		}
	}
}
