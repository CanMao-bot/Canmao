package ai

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/allow"
	"gobot/store/mood"
	"gobot/store/perm"
	"gobot/store/persona"
	"gobot/store/session"
	"gobot/store/usage"
)

// B15 的交付物是这组测试，不是“这次改对了”。
//
// 隐式前缀缓存从第 0 个 token 逐字节匹配：system prompt 里只要有一个随调用
// 变化的字符，从该字符起（含其后整段会话历史）就再也命中不了。B14 真机
// work 模式 9 次调用、平均单次 Prompt 19724 而只缓存 4437 token，说明能命中的
// 只是"某一处分歧点之前的固定内容"（工具 schema 也在其中，具体构成未逐 token 核实）。
//
// 所以这里用“两次渲染逐字节对比 + 正则黑名单”拦住回归，而不是靠人记住。

// prefixFixture 组装一份包含全部拼装段的 Service：
// persona → ai.system_prompt → mode 纪律 → memory 片段 → 子代理片段 →
// runtime（身份/时间/自述/安全/沟通/环境/心情）→ skills。
// 每段都带独立标记，否则“两次相同”可能只是“这段根本没进 prompt”。
func prefixFixture(t *testing.T) (*Service, *usage.Store) {
	t.Helper()
	promptDir := t.TempDir()
	writePrompt := func(name, text string) {
		t.Helper()
		path := filepath.Join(promptDir, filepath.FromSlash(name)+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePrompt("work", "PREFIX-TEST-DISCIPLINE 工作模式的纪律。")
	writePrompt("code", "PREFIX-TEST-DISCIPLINE 代码模式的纪律。")
	writePrompt("fragments/memory", "PREFIX-TEST-MEMORY 长期记忆纪律。")
	writePrompt("fragments/subagent", "PREFIX-TEST-SUBAGENT 子代理纪律。")

	personaStore, err := persona.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := personaStore.Save(&persona.Persona{Base: "PREFIX-TEST-PERSONA 你叫小炎。"}); err != nil {
		t.Fatal(err)
	}

	workspaceOn := true
	cfg := &core.Config{
		Bot:       core.BotConfig{Name: "小炎", MasterID: "1", TimezoneName: "Asia/Shanghai"},
		Data:      core.DataConfig{Dir: t.TempDir()},
		Workspace: core.WorkspaceConfig{Enabled: &workspaceOn, Dir: t.TempDir()},
		Memory:    core.MemoryConfig{Enabled: true},
		Persona:   core.PersonaConfig{Enabled: true},
		AI: core.AIConfig{
			ModeDefault:  ModeWork,
			Model:        "test-model",
			SessionMode:  "merged",
			PromptDir:    promptDir,
			SystemPrompt: "PREFIX-TEST-OVERRIDE 你叫小炎，说话直爽。",
		},
	}
	dir := t.TempDir()
	permStore, err := perm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := session.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	allowStore, err := allow.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	bot := core.NewBot(cfg)
	bot.SetSender(&transportTestSender{kind: "PREFIX-TEST-TRANSPORT SDK"})
	svc := New(cfg, permStore, sessionStore, allowStore, bot)
	svc.SetPersonaManager(NewPersonaManager(personaStore, bot, cfg))
	svc.SetSkillContext("PREFIX-TEST-SKILL 技能上下文。")

	// 固定“现在”，让时钟不是变量：本组测试唯一的变量是 usage 状态。
	now := time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	usageStore, err := usage.New(t.TempDir(), usage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetUsageStore(usageStore); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		svc.CloseUsage()
		bot.Shutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := bot.Wait(ctx); err != nil {
			t.Error(err)
		}
		svc.prompts.Close()
		_ = usageStore.Close()
		allowStore.Close()
		sessionStore.Close()
		permStore.Close()
	})
	return svc, usageStore
}

func insertUsageSample(t *testing.T, st *usage.Store, at time.Time, mode string, prompt, cached int64) {
	t.Helper()
	err := st.Insert(core.ModelUsage{
		TS: at.Unix(), Mode: mode, Provider: "local-provider", Model: "local-model",
		ModelTokens: core.ModelTokens{Prompt: prompt, Cached: cached, CacheWrite: -1, Completion: -1, Reasoning: -1, Total: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func promptLine(prompt, prefix string) string {
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// firstDiff 只打印第一处分歧附近的字符，避免整段 prompt 刷屏。
func firstDiff(before, after string) string {
	rb, ra := []rune(before), []rune(after)
	i := 0
	for i < len(rb) && i < len(ra) && rb[i] == ra[i] {
		i++
	}
	lo, width := i-30, 60
	if lo < 0 {
		lo = 0
	}
	cut := func(r []rune) string {
		if lo > len(r) {
			lo = len(r)
		}
		tail := r[lo:]
		if len(tail) > width {
			tail = tail[:width]
		}
		return string(tail)
	}
	return fmt.Sprintf("第一处不同在第 %d 个字符（共 %d / %d 个字符）:\n  改前…%s…\n  改后…%s…",
		i+1, len(rb), len(ra), cut(rb), cut(ra))
}

func differingLines(before, after string) []string {
	lb, la := strings.Split(before, "\n"), strings.Split(after, "\n")
	total := len(lb)
	if len(la) > total {
		total = len(la)
	}
	var out []string
	for i := 0; i < total; i++ {
		var x, y string
		if i < len(lb) {
			x = lb[i]
		}
		if i < len(la) {
			y = la[i]
		}
		if x != y {
			out = append(out, fmt.Sprintf("行 %d:\n  - %s\n  + %s", i+1, x, y))
		}
	}
	return out
}

// 核心回归：连续渲染两次 system prompt，中间制造一次真实的 usage 变化，
// 断言逐字节相同。命中率/样本数/快照时间只要有一个漏回 prompt，这里立刻变红。
func TestPromptPrefixStableWhenUsageChanges(t *testing.T) {
	svc, st := prefixFixture(t)
	ses := &session.Session{Mode: ModeWork, GroupID: "G1"}
	before := svc.systemPrompt(ses)

	now := svc.currentTime()
	insertUsageSample(t, st, now, ModeWork, 100, 40)
	insertUsageSample(t, st, now, ModeWork, 100, 60)
	// 同时推进聚合快照时间 90 秒：既换数字，也换快照时间戳（旧口径会在这里输出“已过期”）。
	if err := svc.usage.refresh(context.Background(), now.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	after := svc.systemPrompt(ses)

	// 前提校验：变化必须真的发生了，否则“两次相同”是假通过。
	rows, err := st.Query(context.Background(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix(), usage.ByMode)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].RateCalls != 2 || rows[0].RatePrompt != 200 || rows[0].RateCached != 100 {
		t.Fatalf("usage 样本没有按预期变化，本测试会空转: %+v", rows)
	}
	if snap := svc.usage.recent.Load(); snap == nil || !snap.At.Equal(now.Add(90*time.Second)) {
		t.Fatalf("聚合快照没有刷新，本测试会空转: %+v", snap)
	}

	if before != after {
		t.Fatalf("usage 变化后 system prompt 逐字节变了（隐式前缀缓存会从分歧处断掉，其后的历史全部不命中）:\n%s",
			firstDiff(before, after))
	}
}

// 最终 prompt 里不许出现任何随调用变化的统计数字或时间戳。
// 用正则断言，不用“长度>0”：长度断言对“把 22.5% 塞回去”完全无感。
func TestFinalPromptCarriesNoPerCallStatistics(t *testing.T) {
	svc, st := prefixFixture(t)
	now := svc.currentTime()
	// 塞够样本，让旧口径有数字可写（旧代码会输出“近7日 50.0%；有效 2 次，Prompt 200…快照…”）。
	for i := 0; i < 2; i++ {
		insertUsageSample(t, st, now, ModeWork, 100, 50)
	}
	if err := svc.usage.refresh(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})

	for _, deny := range []struct{ name, pattern string }{
		{"快照时间戳", `快照`},
		{"百分比", `\d+(\.\d+)?\s*%`},
		{"有效 N 次", `有效\s*\d+\s*次`},
		{"Prompt 计数", `Prompt\s*\d+`},
		{"Cached 计数", `Cached\s*\d+`},
		{"30 秒刷新周期", `每\s*30\s*秒`},
		{"快照刷新提示", `已过期`},
	} {
		re := regexp.MustCompile(deny.pattern)
		if hit := re.FindString(prompt); hit != "" {
			t.Fatalf("最终 prompt 命中禁用模式 %s(%s): %q", deny.name, deny.pattern, hit)
		}
	}

	// 自述里的 mode 行只允许出现固定的 mode 名和固定的 “B14” 标签，其余数字一律不许有。
	line := promptLine(prompt, "- 当前会话 mode:")
	if line == "" {
		t.Fatal("运行时自述缺少 mode 行")
	}
	if rest := strings.ReplaceAll(line, "B14", ""); regexp.MustCompile(`\d`).MatchString(rest) {
		t.Fatalf("mode 行里出现了随调用变化的数字: %q", line)
	}
	if !strings.Contains(line, "见 /usage") {
		t.Fatalf("mode 行没有把读者指向 /usage: %q", line)
	}

	// 采集未启用时的文案同样不许带数字（除了固定的 B14 标签）。
	off := strings.ReplaceAll((&Service{}).usageSelfDescription(), "B14", "")
	if regexp.MustCompile(`\d|[%]|快照`).MatchString(off) {
		t.Fatalf("采集未启用文案出现数字/百分比/快照: %q", off)
	}
}

// 相等断言只有在“每段都真的进了 prompt”时才有意义。
// 这里逐段点名，同时把当前拼装顺序钉住：④ 把动态段挪到历史之后时，
// 这个顺序断言会主动报错，逼改动者更新测试而不是悄悄改变结构。
func TestPrefixFixtureCoversEveryAssemblySegment(t *testing.T) {
	svc, _ := prefixFixture(t)
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})

	segments := []struct{ name, marker string }{
		{"persona", "=== 你的设定(人设) ==="},
		{"ai.system_prompt", "PREFIX-TEST-OVERRIDE"},
		{"mode 纪律", "PREFIX-TEST-DISCIPLINE"},
		{"memory 片段", "PREFIX-TEST-MEMORY"},
		{"子代理片段", "PREFIX-TEST-SUBAGENT"},
		{"runtime 身份", "你的身份: "},
		{"runtime 时间", "=== 当前时间 ==="},
		{"runtime 自述", "=== 运行时自述（程序事实，不是推断）==="},
		{"runtime 安全规则", "=== 安全规则 ==="},
		{"runtime 即时沟通", "=== 即时沟通 ==="},
		{"runtime 运行环境", "=== 自主查阅与运行环境 ==="},
		{"skills", "=== 可用技能 (Skills) ==="},
	}
	last := -1
	for _, seg := range segments {
		at := strings.Index(prompt, seg.marker)
		if at < 0 {
			t.Fatalf("拼装段 %s 没有进入 prompt（缺 %q），相等断言会变成空转", seg.name, seg.marker)
		}
		if at < last {
			t.Fatalf("拼装段 %s 的顺序变了：%q 出现在前一段之前", seg.name, seg.marker)
		}
		last = at
	}
}

// B15 ③ 的实测结论，钉成可执行证据：时钟前进 1 秒，除“当前时间”那一行外
// prompt 逐字节不变。也就是说第一处前缀分歧来自当前时间（秒级），不是命中率——
// 这就是“只修自述”仍然命中不了历史的原因。
//
// ④ 把时间挪到历史之后时，必须刻意改掉这条测试：它证明的正是待修的缺陷。
func TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances(t *testing.T) {
	svc, _ := prefixFixture(t)
	ses := &session.Session{Mode: ModeWork, GroupID: "G1"}
	now := svc.currentTime()
	before := svc.systemPrompt(ses)
	svc.now = func() time.Time { return now.Add(time.Second) }
	after := svc.systemPrompt(ses)

	diff := differingLines(before, after)
	if len(diff) != 1 {
		t.Fatalf("时钟前进 1 秒应只有当前时间行变化，实际变了 %d 行:\n%s", len(diff), strings.Join(diff, "\n"))
	}
	timeLine := regexp.MustCompile(`^.+：\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}（.+）$`)
	if !timeLine.MatchString(promptLine(after, "北京时间")) {
		t.Fatalf("变化的不是当前时间行，而是: %s", diff[0])
	}
}

// ③ 心情段实测（不凭注释猜）：
//   - 连续两次渲染完全相同 → 它不随时间漂移，也不是每轮随机；
//   - 只有状态跃迁（Apply）才变 → 归 B 类低频变动；
//   - 但 scheduleMood 在每轮回复后都会跑一次检测，delta≠0 就 Apply，
//     所以生产频率接近“每轮”。它现在排在当前时间之后，是 ④ 之后的下一处断点。
func TestMoodSegmentChangesOnlyOnStateTransition(t *testing.T) {
	svc, _ := prefixFixture(t)
	moodStore, err := mood.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc.cfg.Mood.Enabled = true
	mgr := NewMoodManager(moodStore, svc.bot, 10)
	svc.SetMoodManager(mgr)

	ses := &session.Session{Mode: ModeWork, GroupID: "G1"}
	first := svc.systemPrompt(ses)
	again := svc.systemPrompt(ses)
	if first != again {
		t.Fatalf("没有状态跃迁时心情段自己变了:\n%s", firstDiff(first, again))
	}
	if line := promptLine(first, "心情值:"); line != "心情值: 50/100 (平静)" {
		t.Fatalf("默认心情段不符预期: %q", line)
	}

	if _, err := mgr.Apply(-15, "sad", "被用户负面评价"); err != nil {
		t.Fatal(err)
	}
	third := svc.systemPrompt(ses)
	if line := promptLine(third, "心情值:"); line != "心情值: 35/100 (低落)" {
		t.Fatalf("心情跃迁后 prompt 未反映新状态: %q", line)
	}
	if third == first {
		t.Fatal("心情段没有进入 prompt（跃迁后文本不变）")
	}

	// 时间前进不改心情：唯一变化的仍然是当前时间行。
	now := svc.currentTime()
	fourth := svc.systemPrompt(ses)
	svc.now = func() time.Time { return now.Add(time.Minute) }
	fifth := svc.systemPrompt(ses)
	if diff := differingLines(fourth, fifth); len(diff) != 1 {
		t.Fatalf("时钟前进时心情段跟着变了（说明它按时间漂移，属 C 类）:\n%s", strings.Join(diff, "\n"))
	}
}