package ai

import (
	"testing"

	"gobot/core"
	"gobot/store/session"
)

func coreCfgCompact() *core.Config {
	return &core.Config{AI: core.AIConfig{CompactToken: 9999}}
}

func coreCfgDefault() *core.Config {
	return &core.Config{AI: core.AIConfig{MaxTokens: 2048}}
}

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"你好世界", 4},                     // 4 个中文字 = 4
		{"hello world", 2},              // 11 字符 / 4 = 2
		{"", 0},                         // 空
		{"你好 hello 世界 world", 4 + 13/4}, // 4 + 3
	}
	for _, c := range cases {
		got := estimateTokens(c.in)
		if got != c.want {
			t.Errorf("estimateTokens(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestSessionStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := session.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 首次获取自动创建
	s1, err := st.GetCurrent("private", "", "10001", "会话A")
	if err != nil {
		t.Fatal(err)
	}
	if s1.ID == 0 {
		t.Fatal("会话 ID 不应为 0")
	}

	// 追加
	st.Append(s1.ID, []session.Message{{Role: "user", Content: "hi"}}, 10)
	s2, _ := st.GetCurrent("private", "", "10001", "")
	if s2.ID != s1.ID {
		t.Fatal("GetCurrent 应返回同一会话")
	}
	if len(s2.Messages) != 1 {
		t.Fatalf("消息数 = %d, want 1", len(s2.Messages))
	}

	// 新建会话并切换
	s3, err := st.Create("private", "", "10001", "会话B")
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := st.GetCurrent("private", "", "10001", "")
	if cur.ID != s3.ID {
		t.Fatalf("当前会话应为新会话 %d, got %d", s3.ID, cur.ID)
	}

	// 列表
	list, _ := st.List("private", "", "10001")
	if len(list) != 2 {
		t.Fatalf("会话数 = %d, want 2", len(list))
	}

	// 摘要
	st.SetSummary(s1.ID, "测试摘要")
	s1b, _ := st.Get(s1.ID)
	if s1b.Summary != "测试摘要" {
		t.Fatalf("summary = %q", s1b.Summary)
	}

	// 删除
	st.Delete(s1.ID)
	gone, _ := st.Get(s1.ID)
	if gone != nil {
		t.Fatal("删除后应返回 nil")
	}
}

func TestCompactThreshold(t *testing.T) {
	cfg := coreCfgCompact()
	svc := &Service{cfg: cfg, models: NewModelRegistry(&cfg.AI)}
	if svc.compactThreshold() != 9999 {
		t.Fatalf("compactThreshold = %d, want 9999", svc.compactThreshold())
	}
	// B21 语义：未收录模型走 ai.default_context_window(默认 1048576)，
	// 不再回退写死的 64000。预算 = min(窗口*70%, 窗口-output-窗口/20)，
	// 压缩阈值 = 预算*80% = 734003*0.8 = 587202。
	cfg2 := &core.Config{AI: core.AIConfig{MaxTokens: 2048, DefaultContextWindow: 1048576}}
	svc2 := &Service{cfg: cfg2, models: NewModelRegistry(&cfg2.AI)}
	if svc2.compactThreshold() != 587202 {
		t.Fatalf("compactThreshold = %d, want 587202", svc2.compactThreshold())
	}
	// 显式设置默认窗口
	cfg3 := &core.Config{AI: core.AIConfig{DefaultContextWindow: 128000}}
	svc3 := &Service{cfg: cfg3, models: NewModelRegistry(&cfg3.AI)}
	if svc3.compactThreshold() != 71680 {
		t.Fatalf("compactThreshold = %d, want 71680", svc3.compactThreshold())
	}
	// 内置表命中不受默认值影响
	_ = knownContextWindows["gpt-4o"]
	if got := knownContextWindows["gpt-4o"]; got != 128000 {
		t.Fatalf("gpt-4o 上下文窗口 = %d, want 128000", got)
	}
	// 旧字段 ai.context_window 已废弃：即使配了 64000 也不再影响未收录模型。
	cfg4 := &core.Config{AI: core.AIConfig{ContextWindow: 64000}}
	svc4 := &Service{cfg: cfg4, models: NewModelRegistry(&cfg4.AI)}
	if got := svc4.models.ContextWindow(); got != 1048576 {
		t.Fatalf("废弃 context_window 仍生效: ContextWindow = %d, want 1048576", got)
	}
	// 新字段就是未收录模型的默认值，显示来源应为“默认”。
	cfg5 := &core.Config{AI: core.AIConfig{DefaultContextWindow: 65536}}
	svc5 := &Service{cfg: cfg5, models: NewModelRegistry(&cfg5.AI)}
	if got := svc5.models.ContextWindow(); got != 65536 {
		t.Fatalf("ContextWindow = %d, want 65536", got)
	}
	if win, src := svc5.models.ResolveWindow("", "unlisted-model"); win != 65536 || src != WindowSourceDefault {
		t.Fatalf("ResolveWindow = %d/%s, want 65536/default", win, src)
	}
}
