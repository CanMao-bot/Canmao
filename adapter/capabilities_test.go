package adapter

import (
	"testing"

	"gobot/core"
)

// 编译期先钉死一层: 这些接口一旦在 *QQBot 上消失, 测试包直接编译失败,
// 不会等到生产环境类型断言返回 ok=false 才暴露。
var (
	_ core.MessageHistory      = (*QQBot)(nil)
	_ core.MessageGetter       = (*QQBot)(nil)
	_ core.TransportDescriber  = (*QQBot)(nil)
	_ core.SendShapeReporter   = (*QQBot)(nil)
	_ core.ProactiveCapability = (*QQBot)(nil)
	_ core.ReceiptSender       = (*QQBot)(nil)
	_ core.FileUploader        = (*QQBot)(nil)
	_ core.GroupInfoGetter     = (*QQBot)(nil)
	_ core.GroupAdminClient    = (*QQBot)(nil)
	_ core.MessageRetractor    = (*QQBot)(nil)
	_ core.GroupRequestClient  = (*QQBot)(nil)
	_ core.SelfMemberGetter    = (*QQBot)(nil)
	_ core.QQAPIClient         = (*QQBot)(nil)
	_ core.BotRoleGetter       = (*QQBot)(nil)
	_ core.TypingNotifier      = (*QQBot)(nil)
)

// productionShapeBot 组装生产形态: 真实适配器类型 + core.Bot.SetSender。
// 测试替身自己实现能力接口会掩盖断链, 所以这里刻意不用替身。
func productionShapeBot(t *testing.T) (*QQBot, *core.Bot) {
	t.Helper()
	qq, err := New(Config{AppID: "test-app", Secret: "test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	bot := core.NewBot(&core.Config{})
	t.Cleanup(bot.Shutdown)
	bot.SetSender(qq)
	return qq, bot
}

// TestQQBotSenderCapabilitiesUnderProductionShape 逐个验证仓库里所有
// `.(core.Xxx)` 能力断言在生产适配器上是否成立。任何只有替身实现、生产
// 没实现的接口都会在这里失败。
func TestQQBotSenderCapabilitiesUnderProductionShape(t *testing.T) {
	_, bot := productionShapeBot(t)
	checks := []struct {
		name string
		ok   func(core.Sender) bool
	}{
		{"core.MessageHistory", func(s core.Sender) bool { _, ok := s.(core.MessageHistory); return ok }},
		{"core.MessageGetter", func(s core.Sender) bool { _, ok := s.(core.MessageGetter); return ok }},
		{"core.TransportDescriber", func(s core.Sender) bool { _, ok := s.(core.TransportDescriber); return ok }},
		{"core.SendShapeReporter", func(s core.Sender) bool { _, ok := s.(core.SendShapeReporter); return ok }},
		{"core.ProactiveCapability", func(s core.Sender) bool { _, ok := s.(core.ProactiveCapability); return ok }},
		{"core.ReceiptSender", func(s core.Sender) bool { _, ok := s.(core.ReceiptSender); return ok }},
		{"core.FileUploader", func(s core.Sender) bool { _, ok := s.(core.FileUploader); return ok }},
		{"core.GroupInfoGetter", func(s core.Sender) bool { _, ok := s.(core.GroupInfoGetter); return ok }},
		{"core.GroupAdminClient", func(s core.Sender) bool { _, ok := s.(core.GroupAdminClient); return ok }},
		{"core.MessageRetractor", func(s core.Sender) bool { _, ok := s.(core.MessageRetractor); return ok }},
		{"core.GroupRequestClient", func(s core.Sender) bool { _, ok := s.(core.GroupRequestClient); return ok }},
		{"core.SelfMemberGetter", func(s core.Sender) bool { _, ok := s.(core.SelfMemberGetter); return ok }},
		{"core.QQAPIClient", func(s core.Sender) bool { _, ok := s.(core.QQAPIClient); return ok }},
		{"core.BotRoleGetter", func(s core.Sender) bool { _, ok := s.(core.BotRoleGetter); return ok }},
		{"core.TypingNotifier", func(s core.Sender) bool { _, ok := s.(core.TypingNotifier); return ok }},
	}
	for _, check := range checks {
		if !check.ok(bot.Sender) {
			t.Errorf("生产适配器 *QQBot 未实现 %s: 该能力在生产会静默退回/报“不提供”", check.name)
		}
	}
}

// TestQQBotHistoryUnderProductionSender 是本次断链的回归测试:
// 用真实适配器类型做 SetSender, 走与 main.go 相同的路径, 断言
// Sender.(core.MessageHistory) 成功且缓存语义(scope/limit/before/升序)正确。
func TestQQBotHistoryUnderProductionSender(t *testing.T) {
	qq, bot := productionShapeBot(t)
	target := sendTarget{groupID: "G1"}
	qq.history.put(target, "m1", "", core.MessageInfo{MessageID: "m1", GroupID: "G1", Role: "assistant", Time: 10, RawMessage: "第一条"})
	qq.history.put(target, "m2", "", core.MessageInfo{MessageID: "m2", GroupID: "G1", Role: "user", Time: 20, RawMessage: "第二条"})
	qq.history.put(target, "m3", "", core.MessageInfo{MessageID: "m3", GroupID: "G1", Role: "user", Time: 30, RawMessage: "第三条"})

	history, ok := bot.Sender.(core.MessageHistory)
	if !ok {
		t.Fatal("生产适配器 *QQBot 未实现 core.MessageHistory: get_chat_history 会恒返回“当前连接不提供聊天记录”")
	}
	rows := history.RecentMessages(core.ConversationScope("G1", ""), 2, 0)
	if len(rows) != 2 || rows[0].MessageID != "m2" || rows[1].MessageID != "m3" {
		t.Fatalf("RecentMessages(limit=2) 应返回最近两条且按时间升序: %+v", rows)
	}
	rows = history.RecentMessages(core.ConversationScope("G1", ""), 10, 20)
	if len(rows) != 1 || rows[0].MessageID != "m1" {
		t.Fatalf("RecentMessages(before=20) 应只返回更早的 m1: %+v", rows)
	}
	if rows := history.RecentMessages(core.ConversationScope("U9", ""), 10, 0); len(rows) != 0 {
		t.Fatalf("其它会话不应读到本群记录: %+v", rows)
	}
}
