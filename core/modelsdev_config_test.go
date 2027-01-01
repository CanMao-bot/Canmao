package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelsDevConfigDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	body := "ai:\n  default_context_window: 262144\n  models_dev:\n    proxy: http://127.0.0.1:7890\n    providers:\n      token-plan: alibaba-token-plan\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.DefaultContextWindow != 262144 {
		t.Fatalf("default_context_window = %d", cfg.AI.DefaultContextWindow)
	}
	md := cfg.AI.ModelsDev
	if md.Enabled == nil || !*md.Enabled {
		t.Fatal("models_dev 应默认开启")
	}
	if md.URL != "https://models.dev/api.json" || md.TimeoutSeconds != 20 || md.RefreshHours != 24 {
		t.Fatalf("默认值 = %+v", md)
	}
	if md.Proxy != "http://127.0.0.1:7890" || md.Providers["token-plan"] != "alibaba-token-plan" {
		t.Fatalf("显式配置未生效: %+v", md)
	}
}

func TestDeprecatedContextWindowDoesNotOverrideDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("ai:\n  context_window: 64000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI.DefaultContextWindow != 1048576 {
		t.Fatalf("未收录模型默认值 = %d, want 1048576", cfg.AI.DefaultContextWindow)
	}
}

func TestExampleConfigParses(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml 解析失败: %v", err)
	}
	if cfg.AI.DefaultContextWindow != 1048576 {
		t.Fatalf("示例默认上下文 = %d", cfg.AI.DefaultContextWindow)
	}
	if cfg.AI.ModelsDev.Providers["token-plan"] != "alibaba-token-plan" {
		t.Fatalf("示例 provider 映射 = %+v", cfg.AI.ModelsDev.Providers)
	}
}
