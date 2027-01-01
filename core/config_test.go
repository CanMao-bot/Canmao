package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 默认时区必须是 Asia/Shanghai，且换算不依赖运行机器的本地时区。
func TestBotLocationDefaultsToShanghai(t *testing.T) {
	cfg := &Config{}
	cfg.applyDefaults()
	if cfg.Bot.TimezoneName != "Asia/Shanghai" {
		t.Fatalf("默认时区 = %q", cfg.Bot.TimezoneName)
	}
	loc, err := cfg.BotLocation()
	if err != nil {
		t.Fatal(err)
	}
	utc := time.Date(2026, 12, 8, 15, 4, 0, 0, time.UTC)
	if got := utc.In(loc).Format("2006-01-02 15:04"); got != "2026-12-08 23:04" {
		t.Fatalf("北京时间 = %q", got)
	}

	cfg.Bot.TimezoneName = "UTC"
	loc, err = cfg.BotLocation()
	if err != nil {
		t.Fatal(err)
	}
	if got := utc.In(loc).Format("2006-01-02 15:04"); got != "2026-12-08 15:04" {
		t.Fatalf("UTC = %q", got)
	}
}

func TestBotLocationRejectsUnknownZone(t *testing.T) {
	cfg := &Config{Bot: BotConfig{TimezoneName: "Not/AZone"}}
	if _, err := cfg.BotLocation(); err == nil {
		t.Fatal("非法时区必须返回错误")
	}
}

// 启动时拦截非法时区，避免运行期悄悄退回本地时区。
func TestLoadConfigRejectsInvalidBotTimezone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("bot:\n  timezone_name: Not/AZone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "timezone_name") {
		t.Fatalf("期望 timezone_name 错误, got %v", err)
	}
}
