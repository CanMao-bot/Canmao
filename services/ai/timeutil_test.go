package ai

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/session"
)

func fixedUTC() time.Time {
	return time.Date(2026, 12, 8, 15, 4, 5, 0, time.UTC)
}

func timeService(t *testing.T, zone string) *Service {
	t.Helper()
	cfg := &core.Config{
		Bot: core.BotConfig{Name: "BOT", TimezoneName: zone},
		AI:  core.AIConfig{ModeDefault: ModeWork},
	}
	bot := core.NewBot(cfg)
	t.Cleanup(bot.Shutdown)
	return &Service{
		cfg: cfg,
		bot: bot,
		now: func() time.Time { return fixedUTC() },
	}
}

// 固定 UTC 输入，断言按 Asia/Shanghai 渲染；不读取本机 time.Local。
func TestCurrentTimeUsesConfiguredTimezone(t *testing.T) {
	svc := timeService(t, "Asia/Shanghai")
	if got := svc.currentTime().Format("2006-01-02 15:04:05"); got != "2026-12-08 23:04:05" {
		t.Fatalf("北京时间 = %q", got)
	}
	if loc := svc.botLocation().String(); loc != "Asia/Shanghai" {
		t.Fatalf("时区 = %q", loc)
	}

	svc = timeService(t, "UTC")
	if got := svc.currentTime().Format("2006-01-02 15:04:05"); got != "2026-12-08 15:04:05" {
		t.Fatalf("UTC = %q", got)
	}
}

func TestRuntimePromptInjectsBeijingTime(t *testing.T) {
	dir := t.TempDir()
	writePromptFile(t, filepath.Join(dir, "work.md"), "MODE_TIME_MARKER")
	store := NewPromptStore(dir, promptFallbacks(), time.Hour)
	t.Cleanup(store.Close)

	svc := timeService(t, "Asia/Shanghai")
	svc.prompts = store
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork})
	for _, want := range []string{
		"=== 当前时间 ===",
		"北京时间（Asia/Shanghai）",
		"2026-12-08 23:04:05",
		"UTC+08:00",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("runtime 段缺少 %q", want)
		}
	}
	if strings.Index(prompt, "=== 当前时间 ===") > strings.Index(prompt, "=== 安全规则 ===") {
		t.Fatal("当前时间必须排在安全规则之前")
	}
}

// 时区来自配置而不是写死：同一 UTC 时刻在 UTC 配置下必须显示 15:04。
func TestRuntimePromptHonorsConfiguredTimezone(t *testing.T) {
	svc := timeService(t, "UTC")
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork})
	for _, want := range []string{"2026-12-08 15:04:05", "UTC+00:00"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("runtime 段缺少 %q", want)
		}
	}
	if strings.Contains(prompt, "2026-12-08 23:04:05") {
		t.Fatal("UTC 配置下不应出现北京时间换算")
	}
}

func TestHistoryIndexUsesConfiguredTimezone(t *testing.T) {
	svc := timeService(t, "Asia/Shanghai")
	ses := &session.Session{Messages: []session.Message{{
		Role:    "user",
		Content: "hi",
		Time:    fixedUTC().Unix(),
	}}}
	msgs := svc.buildContextMessages(ses, "")
	var joined strings.Builder
	for _, m := range msgs {
		joined.WriteString(m.TextContent())
		joined.WriteString("\n")
	}
	if !strings.Contains(joined.String(), "#1 user 12-08 23:04") {
		t.Fatalf("历史时间索引未使用北京时间:\n%s", joined.String())
	}
}

func TestUTCOffsetLabel(t *testing.T) {
	svc := timeService(t, "Asia/Shanghai")
	if got := utcOffsetLabel(svc.currentTime()); got != "UTC+08:00" {
		t.Fatalf("offset = %q", got)
	}
}
