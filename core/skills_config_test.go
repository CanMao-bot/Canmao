package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkillsConfigDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	if err := os.WriteFile(path, []byte("data:\n  dir: data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Skills.Dir != filepath.Join(dir, "skills") {
		t.Fatalf("skills.dir = %q", cfg.Skills.Dir)
	}
	if cfg.Skills.LearnedDir != filepath.Join(dir, "data", "skills") {
		t.Fatalf("skills.learned_dir = %q", cfg.Skills.LearnedDir)
	}
	if cfg.Skills.RegistryURL != "https://clawhub.ai" || cfg.Skills.TimeoutSeconds != 30 {
		t.Fatalf("registry 默认值不对: %+v", cfg.Skills)
	}
	// 显式配置覆盖
	path2 := filepath.Join(dir, "cfg2.yaml")
	body := "skills:\n  dir: my-skills\n  learned_dir: my-learned\n  registry_url: http://127.0.0.1:9000\n  proxy: http://127.0.0.1:7890\n  timeout_seconds: 12\n"
	if err := os.WriteFile(path2, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := LoadConfig(path2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Skills.Dir != filepath.Join(dir, "my-skills") || cfg2.Skills.LearnedDir != filepath.Join(dir, "my-learned") {
		t.Fatalf("显式目录未生效: %+v", cfg2.Skills)
	}
	if cfg2.Skills.RegistryURL != "http://127.0.0.1:9000" || cfg2.Skills.Proxy != "http://127.0.0.1:7890" || cfg2.Skills.TimeoutSeconds != 12 {
		t.Fatalf("显式 registry 未生效: %+v", cfg2.Skills)
	}
}
