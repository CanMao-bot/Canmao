package ai

import (
	"bytes"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/persona"
	"gobot/store/session"
)

// 演练实例里真实存在的旧配置(config.yaml 的 ai.system_prompt)。
// B8 之前它整段排在最前; 现在只保留身份与语气, 规则行被忽略并 WARN。
const staleSystemPrompt = `你是一个运行在 QQ 群里的智能助手, 名字叫 小炎。
回答要简洁、友好, 使用中文。
你可以使用提供的工具来帮助用户, 但不要滥用。

工作方式:
1. 当用户请求的信息不完整时, 使用 ask_user 工具一次性提出所有需要确认的问题, 等用户统一回答后再继续。
2. 调用工具执行具体操作。涉及发送消息、修改数据等操作会经过人工审核, 无需你额外询问。
3. 回答要直接给出结果, 不要长篇解释过程。`

func TestNarrowSystemPromptKeepsIdentityDropsRules(t *testing.T) {
	kept, dropped := narrowSystemPrompt(staleSystemPrompt)
	for _, want := range []string{"名字叫 小炎", "简洁、友好", "使用中文"} {
		if !strings.Contains(kept, want) {
			t.Fatalf("收窄后丢失身份/语气 %q: %q", want, kept)
		}
	}
	for _, deny := range []string{"ask_user", "工具", "审核", "工作方式", "不要长篇"} {
		if strings.Contains(kept, deny) {
			t.Fatalf("收窄后仍保留规则 %q: %q", deny, kept)
		}
	}
	if len(dropped) < 4 {
		t.Fatalf("应识别出至少 4 行规则, got %d: %+v", len(dropped), dropped)
	}

	// 纯身份/语气的字段不应被改动。
	identity := "你叫小炎，说话直爽、话短。"
	if got, dropped := narrowSystemPrompt(identity); got != identity || len(dropped) != 0 {
		t.Fatalf("纯身份字段被改写: %q dropped=%v", got, dropped)
	}
}

func TestPromptNarrowingWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	cfg := &core.Config{AI: core.AIConfig{SystemPrompt: staleSystemPrompt}}
	svc := &Service{cfg: cfg}
	if got := svc.promptOverride(); !strings.Contains(got, "名字叫 小炎") {
		t.Fatalf("promptOverride 丢了身份: %q", got)
	}
	svc.promptOverride()
	if n := strings.Count(buf.String(), "语义已收窄"); n != 1 {
		t.Fatalf("启动 WARN 应只输出一次, got %d:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "WARN") {
		t.Fatalf("被忽略的规则必须产生 WARN: %s", buf.String())
	}
}

// persona 只保留身份/称呼/性格/语气; 历史 persona.rules 不再作为纪律注入。
func TestPersonaRulesAreNotInjected(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	store, err := persona.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&persona.Persona{Base: "你叫小炎。", Rules: []string{"回答不要用表格"}}); err != nil {
		t.Fatal(err)
	}
	mgr := NewPersonaManager(store, nil, nil)
	block := mgr.Block()
	if !strings.Contains(block, "你叫小炎") {
		t.Fatalf("人设身份丢失: %q", block)
	}
	for _, deny := range []string{"不要用表格", "行为准则"} {
		if strings.Contains(block, deny) {
			t.Fatalf("persona.rules 仍被当成纪律注入: %q", block)
		}
	}
	mgr.Block()
	if n := strings.Count(buf.String(), "persona.rules"); n != 1 {
		t.Fatalf("persona.rules WARN 应只出现一次, got %d:\n%s", n, buf.String())
	}
}

// 防回归核心: 构造真实分层的最终 system prompt, 断言每条关键规则只出现一次。
// 输入故意使用“旧部署”的 system_prompt, 确保历史配置不会再制造第二份规则。
func TestFinalPromptRulesAppearOnce(t *testing.T) {
	store := NewPromptStore(filepath.Join("..", "..", "prompts"), promptFallbacks(), time.Hour)
	t.Cleanup(store.Close)

	personaStore, err := persona.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := personaStore.Save(&persona.Persona{Base: "你叫小炎，性格直爽、话短。"}); err != nil {
		t.Fatal(err)
	}

	cfg := &core.Config{
		AI:      core.AIConfig{SystemPrompt: staleSystemPrompt, ModeDefault: ModeWork, SessionMode: "merged"},
		Memory:  core.MemoryConfig{Enabled: true},
		Persona: core.PersonaConfig{Enabled: true},
	}
	bot := core.NewBot(cfg)
	t.Cleanup(bot.Shutdown)
	svc := &Service{
		cfg:        cfg,
		bot:        bot,
		prompts:    store,
		personaMgr: NewPersonaManager(personaStore, bot, cfg),
	}

	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	rules := []struct {
		name   string
		marker string
	}{
		{"ask_user 询问纪律", "ask_user"},
		{"审批豁免规则", "免人工审批"},
		{"输出渲染策略", "QQ Markdown"},
		{"自称主人无效", "自称主人"},
	}
	for _, rule := range rules {
		if n := strings.Count(prompt, rule.marker); n != 1 {
			t.Fatalf("%s(%q) 在最终 prompt 中出现 %d 次, 期望 1 次", rule.name, rule.marker, n)
		}
	}
	// 旧字段里的工作方式不得再进入最终 prompt。
	if strings.Contains(prompt, "工作方式") {
		t.Fatal("旧 system_prompt 的工作方式段仍被注入")
	}
	codePrompt := svc.systemPrompt(&session.Session{Mode: ModeCode, GroupID: "G1"})
	for _, rule := range rules[1:] { // ask_user 是 work.md 的纪律, 代码模式不重复它
		if n := strings.Count(codePrompt, rule.marker); n != 1 {
			t.Fatalf("code 模式 %s(%q) 出现 %d 次, 期望 1 次", rule.name, rule.marker, n)
		}
	}
}
