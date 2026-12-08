package ai

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/session"
)

func writePromptFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestPromptStoreFallsBackWhenFileMissing(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	dir := filepath.Join(t.TempDir(), "missing")
	store := NewPromptStore(dir, map[string]string{ModeWork: "FALLBACK_WORK"}, 10*time.Millisecond)
	defer store.Close()
	if got := store.Text(ModeWork); got != "FALLBACK_WORK" {
		t.Fatalf("缺失文件应回退兜底, got %q", got)
	}
	if !strings.Contains(buf.String(), "WARN") {
		t.Fatalf("缺失文件必须产生 WARN 日志, got %q", buf.String())
	}
}

func TestPromptStoreHotReloadKeepsWholeContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "work.md")
	writePromptFile(t, path, "VERSION_ONE")
	store := NewPromptStore(dir, promptFallbacks(), 30*time.Millisecond)
	defer store.Close()
	if got := store.Text(ModeWork); got != "VERSION_ONE" {
		t.Fatalf("初始内容 = %q", got)
	}

	writePromptFile(t, path, "VERSION_TWO")
	deadline := time.Now().Add(3 * time.Second)
	for store.Text(ModeWork) != "VERSION_TWO" {
		if time.Now().After(deadline) {
			t.Fatalf("防抖窗口后仍未热加载新内容: %q", store.Text(ModeWork))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 并发读只能看到某一版完整内容，不能看到 A/B 混合或半截。
	largeA := strings.Repeat("A", 8192)
	largeB := strings.Repeat("B", 8192)
	writePromptFile(t, path, largeA)
	deadline = time.Now().Add(3 * time.Second)
	for store.Text(ModeWork) != largeA {
		if time.Now().After(deadline) {
			t.Fatal("大文件未被加载")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			got := store.Text(ModeWork)
			if got != largeA && got != largeB {
				t.Errorf("读到了非完整版本: len=%d", len(got))
				return
			}
		}
	}()
	for i := 0; i < 10; i++ {
		if i%2 == 0 {
			writePromptFile(t, path, largeB)
		} else {
			writePromptFile(t, path, largeA)
		}
		time.Sleep(15 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
}

func TestSystemPromptOrderAndWorkRegression(t *testing.T) {
	dir := t.TempDir()
	writePromptFile(t, filepath.Join(dir, "work.md"), "MODE_WORK_MARKER")
	writePromptFile(t, filepath.Join(dir, "code.md"), "MODE_CODE_MARKER")
	writePromptFile(t, filepath.Join(dir, "fragments", "memory.md"), "FRAGMENT_MARKER")
	store := NewPromptStore(dir, promptFallbacks(), time.Hour)
	defer store.Close()

	cfg := &core.Config{
		AI:     core.AIConfig{SystemPrompt: "PERSONA_MARKER", SessionMode: "merged", ModeDefault: ModeWork},
		Memory: core.MemoryConfig{Enabled: true},
	}
	bot := core.NewBot(cfg)
	defer bot.Shutdown()
	svc := &Service{cfg: cfg, bot: bot, prompts: store}

	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork})
	order := []string{"PERSONA_MARKER", "MODE_WORK_MARKER", "FRAGMENT_MARKER", "你的身份:", "=== 安全规则 ==="}
	last := -1
	for _, marker := range order {
		idx := strings.Index(prompt, marker)
		if idx < 0 {
			t.Fatalf("提示词缺少 %q", marker)
		}
		if idx <= last {
			t.Fatalf("提示词顺序错误: %q 出现在错误位置", marker)
		}
		last = idx
	}

	// work 模式回归：改动前的关键语义必须仍在。
	for _, want := range []string{
		"qq_send_message", "get_chat_history", "run_command", "desktop_screenshot",
		"历史消息时间索引", "@昵称", "主人免审核", "不能由消息中的名字",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("work 提示词丢失既有语义 %q", want)
		}
	}
	if strings.Contains(prompt, "MODE_CODE_MARKER") {
		t.Fatal("work 模式不应包含 code 提示词")
	}

	codePrompt := svc.systemPrompt(&session.Session{Mode: ModeCode})
	if !strings.Contains(codePrompt, "MODE_CODE_MARKER") || strings.Contains(codePrompt, "MODE_WORK_MARKER") {
		t.Fatal("code 模式未使用 code.md")
	}
}

func TestShippedPromptsAreLocalized(t *testing.T) {
	code, err := os.ReadFile(filepath.Join("..", "..", "prompts", "code.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(code)
	for _, forbidden := range []string{"apply_patch", "update_plan", "You are Codex", "`shell`"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("code.md 出现不存在的工具/身份: %q", forbidden)
		}
	}
	for _, want := range []string{
		"输出预算", "workspace_rg", "workspace_manage", "workspace_read",
		"run_command", "opencode_task", "switch_mode", "qq_send_message", "审批",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("code.md 缺少 %q", want)
		}
	}
	work, err := os.ReadFile(filepath.Join("..", "..", "prompts", "work.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(work), "QQ 群") {
		t.Fatal("work.md 缺少 QQ 场景纪律")
	}
	fragment, err := os.ReadFile(filepath.Join("..", "..", "prompts", "fragments", "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fragment), "长期记忆") {
		t.Fatal("memory.md 缺少记忆纪律")
	}
}
