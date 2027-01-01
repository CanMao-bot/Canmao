package core

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestModeLockedGroupsParsing(t *testing.T) {
	var cfg Config
	if err := yaml.Unmarshal([]byte("ai:\n  mode_locked: \"g1, g2; g1\"\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.AI.ModeLocked) != 2 || cfg.AI.ModeLocked[0] != "g1" || cfg.AI.ModeLocked[1] != "g2" {
		t.Fatalf("标量解析 = %#v", cfg.AI.ModeLocked)
	}

	var cfg2 Config
	if err := yaml.Unmarshal([]byte("ai:\n  mode_locked:\n    - g3\n    - g4\n"), &cfg2); err != nil {
		t.Fatal(err)
	}
	if len(cfg2.AI.ModeLocked) != 2 || cfg2.AI.ModeLocked[1] != "g4" {
		t.Fatalf("列表解析 = %#v", cfg2.AI.ModeLocked)
	}
}

func TestModeDefaults(t *testing.T) {
	cfg := &Config{}
	cfg.applyDefaults()
	if cfg.AI.ModeDefault != "work" {
		t.Fatalf("mode_default = %q, want work", cfg.AI.ModeDefault)
	}
	if cfg.AI.PromptDir != "prompts" {
		t.Fatalf("prompt_dir = %q, want prompts", cfg.AI.PromptDir)
	}
}
