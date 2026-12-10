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

func joinedMessages(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.TextContent())
		b.WriteString("\n")
	}
	return b.String()
}

func messagePosition(msgs []Message, marker string) int {
	for i, m := range msgs {
		if strings.Contains(m.TextContent(), marker) {
			return i
		}
	}
	return -1
}

// B17 ③: 当前时间不再属于 system prompt 前缀, 但必须仍然注入, 且排在历史之后。
func TestCurrentTimeInjectedAfterHistoryWithConfiguredTimezone(t *testing.T) {
	dir := t.TempDir()
	writePromptFile(t, filepath.Join(dir, "work.md"), "MODE_TIME_MARKER")
	store := NewPromptStore(dir, promptFallbacks(), time.Hour)
	t.Cleanup(store.Close)

	svc := timeService(t, "Asia/Shanghai")
	svc.prompts = store
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork})
	if strings.Contains(prompt, "=== 当前时间 ===") {
		t.Fatal("当前时间必须移到历史之后, 不能留在 system prompt 前缀里")
	}

	ses := &session.Session{Mode: ModeWork, Messages: []session.Message{{
		Role: "user", Content: "TIME-HISTORY-MARKER", Time: fixedUTC().Unix(),
	}}}
	msgs := svc.buildContextMessages(ses, "")
	joined := joinedMessages(msgs)
	for _, want := range []string{
		"=== 当前时间 ===",
		"北京时间（Asia/Shanghai）",
		"2026-12-08 23:04", // 分钟粒度: 秒级对回答时间问题无意义
		"UTC+08:00",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("动态块缺少 %q:\n%s", want, joined)
		}
	}
	histAt := messagePosition(msgs, "TIME-HISTORY-MARKER")
	timeAt := messagePosition(msgs, "=== 当前时间 ===")
	if histAt < 0 || timeAt < 0 || timeAt <= histAt {
		t.Fatalf("当前时间必须在历史之后: history=%d time=%d", histAt, timeAt)
	}
}

// 时区来自配置而不是写死：同一 UTC 时刻在 UTC 配置下必须显示 15:04。
func TestCurrentTimeHonorsConfiguredTimezone(t *testing.T) {
	svc := timeService(t, "UTC")
	joined := joinedMessages(svc.buildContextMessages(&session.Session{Mode: ModeWork}, ""))
	for _, want := range []string{"2026-12-08 15:04", "UTC+00:00"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("动态块缺少 %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "2026-12-08 23:04") {
		t.Fatal("UTC 配置下不应出现北京时间换算")
	}
}

func TestHistoryIndexUsesConfiguredTimezone(t *testing.T) {
	svc := timeService(t, "Asia/Shanghai")
	ses := &session.Session{Messages: []session.Message{{
		Role:    "user",
		Content: "IDX-HISTORY-MARKER",
		Time:    fixedUTC().Unix(),
	}}}
	msgs := svc.buildContextMessages(ses, "")
	joined := joinedMessages(msgs)
	if !strings.Contains(joined, "#1 user 12-08 23:04") {
		t.Fatalf("历史时间索引未使用北京时间:\n%s", joined)
	}
	histAt := messagePosition(msgs, "IDX-HISTORY-MARKER")
	idxAt := messagePosition(msgs, "[历史消息时间索引")
	if histAt < 0 || idxAt < 0 || idxAt <= histAt {
		t.Fatalf("时间索引必须排在历史之后: history=%d index=%d", histAt, idxAt)
	}
}

func TestUTCOffsetLabel(t *testing.T) {
	svc := timeService(t, "Asia/Shanghai")
	if got := utcOffsetLabel(svc.currentTime()); got != "UTC+08:00" {
		t.Fatalf("offset = %q", got)
	}
}