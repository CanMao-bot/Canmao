package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/autonote"
	"gobot/store/allow"
	"gobot/store/perm"
	"gobot/store/provider"
	"gobot/store/session"
)

// noteCallCounter 按请求里的 model 名区分“主对话”和“蒸馏小模型”，
// 用来断言后台任务没有混进主路径。
type noteCallCounter struct {
	mu   sync.Mutex
	chat int
	note int
}

func (c *noteCallCounter) add(model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if model == "note-model" {
		c.note++
		return
	}
	c.chat++
}

func (c *noteCallCounter) counts() (chat, note int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.chat, c.note
}

func noteTestFixture(t *testing.T, auto bool) (*Service, *core.Bot, *autonote.Service, *noteCallCounter, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &core.Config{
		Bot: core.BotConfig{MasterID: "1"},
		AI: core.AIConfig{
			MaxHistory:    200,
			ContextWindow: 64000,
			Timeout:       10,
			Model:         "test-model",
			MaxTokens:     1024,
		},
		Memory: core.MemoryConfig{AutoModel: "note-model", AutoInterval: 5},
	}
	p, err := perm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := session.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := allow.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	bot := core.NewBot(cfg)
	bot.SetSender(&securitySender{sent: make(chan string, 1024)})
	svc := New(cfg, p, st, a, bot)

	counter := &noteCallCounter{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		counter.add(req.Model)
		if req.Model == "note-model" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": map[string]interface{}{
					"role":    "assistant",
					"content": `{"skip":false,"title":"构建代理","slug":"build-proxy","description":"GOPROXY 指向 goproxy.cn","tags":["构建"],"project":"build","importance":2,"body":"## 结论\n使用 goproxy.cn。","index_line":"确定构建代理"}`,
				},
			}}})
			return
		}
		completeText(w, "已处理。")
	}))
	t.Cleanup(server.Close)

	cfg.AI.BaseURL = server.URL
	prov, err := provider.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc.SetProviderStore(prov)
	if err := svc.models.InitFromConfig(); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(t.TempDir(), "scopes")
	notes := autonote.New(autonote.Config{
		Enabled:  auto,
		Interval: 5,
		Root:     root,
		Logf:     t.Logf,
	})
	svc.SetNotes(notes)
	lifetime, cancel := context.WithCancel(context.Background())
	if auto {
		notes.Start(lifetime)
	}
	t.Cleanup(func() {
		cancel()
		ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_ = notes.Stop(ctx)
		bot.Shutdown()
		waitCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		_ = bot.Wait(waitCtx)
		a.Close()
		st.Close()
		p.Close()
	})
	return svc, bot, notes, counter, root
}

func noteTurnEvent(i int) *core.Event {
	text := fmt.Sprintf("第%d轮：把构建脚本的 GOPROXY 改成 goproxy.cn，并确认 go test 全绿", i)
	return &core.Event{
		Type:       "message",
		DetailType: "private",
		UserID:     "user-1",
		MessageID:  fmt.Sprintf("msg-%d", i),
		RawMessage: text,
		Message:    []core.Segment{core.TextSegment(text)},
	}
}

func TestAutoNotesStayOffMainPath(t *testing.T) {
	svc, bot, notes, counter, root := noteTestFixture(t, true)
	for i := 1; i <= 20; i++ {
		if !svc.Handle(context.Background(), bot, noteTurnEvent(i)) {
			t.Fatalf("第 %d 轮没有被处理", i)
		}
	}
	if err := notes.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	chat, note := counter.counts()
	if chat != 20 {
		t.Fatalf("主路径模型调用次数应为 20（与蒸馏无关）, got=%d", chat)
	}
	if note != 4 {
		t.Fatalf("20 轮应按 5 轮一篇调用 4 次蒸馏模型, got=%d", note)
	}
	files, err := filepath.Glob(filepath.Join(root, "*", "daily", "*", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("应生成 4 篇笔记, got=%d", len(files))
	}
	// 笔记必须带私聊作用域，且私聊内容不能被群检索看到（群与私聊隔离的前提）。
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "scope: private:user-1") {
		t.Fatalf("私聊笔记缺少 scope 元信息:\n%s", body)
	}
}

func TestAutoNotesDisabledKeepsMainPathIdentical(t *testing.T) {
	svc, bot, _, counter, root := noteTestFixture(t, false)
	for i := 1; i <= 20; i++ {
		if !svc.Handle(context.Background(), bot, noteTurnEvent(i)) {
			t.Fatalf("第 %d 轮没有被处理", i)
		}
	}
	chat, note := counter.counts()
	if chat != 20 {
		t.Fatalf("关闭蒸馏后主路径调用次数仍应为 20, got=%d", chat)
	}
	if note != 0 {
		t.Fatalf("关闭蒸馏后不应有蒸馏调用, got=%d", note)
	}
	files, err := filepath.Glob(filepath.Join(root, "*", "daily", "*", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("关闭蒸馏后不应生成笔记, got=%d", len(files))
	}
}
