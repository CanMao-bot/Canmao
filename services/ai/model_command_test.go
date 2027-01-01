package ai

import (
	"context"
	"strings"
	"testing"

	"gobot/store/modelwin"
	"gobot/store/provider"
)

func TestModelCommandRejectsUnknownSubcommandWithoutChangingModel(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel, "qwen3.8-flash"})
	ev := securityEvent("1", "", "/model bogus qwen3.8-flash 1000000")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model 未被处理")
	}
	out := nextReply(t, s)
	if !strings.Contains(out, "未知子命令") {
		t.Fatalf("应提示未知子命令: %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != "old-model" {
		t.Fatalf("非法子命令不应改模型, got %q", d.Providers[0].Model)
	}
}

func TestModelCommandShorthandSetsModelAndContext(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel, "qwen3.8-flash"})
	store, err := modelwin.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.models.SetWindowStore(store)
	ev := securityEvent("1", "", "/model deepseek-ai/deepseek-v4.1-flash 1000000")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model <ID> <tokens> 未被处理")
	}
	out := nextReply(t, s)
	if !strings.Contains(out, "已设置全局默认模型 "+canonicalModel) || !strings.Contains(out, "1000000（手动）") {
		t.Fatalf("reply = %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != canonicalModel {
		t.Fatalf("模型 = %q, want %q", d.Providers[0].Model, canonicalModel)
	}
	if win, src := s.models.ResolveWindow("p", canonicalModel); win != 1000000 || src != WindowSourceManual {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded[strings.ToLower(canonicalModel)] != 1000000 {
		t.Fatalf("手动窗口未持久化: %+v", loaded)
	}
}

func TestModelCommandRejectsInvalidTokens(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel})
	ev := securityEvent("1", "", "/model qwen3.8-flash abc")
	s.handleCommands(context.Background(), s.bot, ev, true)
	if out := nextReply(t, s); !strings.Contains(out, "tokens 必须是正整数") {
		t.Fatalf("reply = %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != "old-model" {
		t.Fatalf("非法 tokens 不应改模型, got %q", d.Providers[0].Model)
	}
}

func TestModelCommandCtsAliasBehavesLikeContext(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel, "qwen3.8-flash"})
	ev := securityEvent("1", "", "/model cts qwen3.8-flash 1000000")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model cts 未被处理")
	}
	if out := nextReply(t, s); !strings.Contains(out, "手动设置上下文 1000000") {
		t.Fatalf("reply = %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != "old-model" {
		t.Fatalf("cts 别名不应把 cts 当作模型设置, got %q", d.Providers[0].Model)
	}
	if win, src := s.models.ResolveWindow("p", "qwen3.8-flash"); win != 1000000 || src != WindowSourceManual {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
}

func TestModelCommandRefreshDoesNotSetModelNamedRefresh(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel})
	ev := securityEvent("1", "", "/model refresh")
	s.handleCommands(context.Background(), s.bot, ev, true)
	if out := nextReply(t, s); !strings.Contains(out, "/models refresh") {
		t.Fatalf("reply = %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != "old-model" {
		t.Fatalf("/model refresh 不应把模型设置成 refresh, got %q", d.Providers[0].Model)
	}
}

func TestUseAliasSwitchesProvider(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel})
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	d.Providers = append(d.Providers, provider.Provider{Name: "other", BaseURL: "http://127.0.0.1:1", APIKey: "k", Model: "m2"})
	d.Current = "other"
	if err := ps.Save(d); err != nil {
		t.Fatal(err)
	}
	ev := securityEvent("1", "", "/use p")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/use 未被处理")
	}
	if out := nextReply(t, s); !strings.Contains(out, "已切换到提供商 p") {
		t.Fatalf("reply = %s", out)
	}
	loaded, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Current != "p" {
		t.Fatalf("Current = %q, want p", loaded.Current)
	}
}

func TestPrivateAISettingsShowsGlobalDefaults(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.MentionOnly = true
	p := 0.05
	s.cfg.AI.ReplyProbability = &p
	s.cfg.Mood.Enabled = true
	s.cfg.Mood.Proactive = true
	ev := securityEvent("1", "", "/ai settings")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/ai settings 未被处理")
	}
	out := nextReply(t, s)
	for _, want := range []string{"全局群 AI 默认设置", "仅@触发：true", "普通消息回复概率：0.05", "主动插话：开启"} {
		if !strings.Contains(out, want) {
			t.Fatalf("私聊 /ai settings 缺少 %q: %s", want, out)
		}
	}
}
