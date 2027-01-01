package ai

import (
	"context"
	"strings"
	"testing"
	"time"

	"gobot/core"
)

func nextReply(t *testing.T, s *Service) string {
	t.Helper()
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		return msg
	case <-time.After(time.Second):
		t.Fatal("没有收到回复")
		return ""
	}
}

func sessionModeOf(t *testing.T, s *Service, groupID string) string {
	t.Helper()
	ses, err := s.session.GetCurrent("group", groupID, "", "")
	if err != nil || ses == nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	return ses.Mode
}

// B18: 主会话不再新进入 code。查询仍要说明迁移路径；已存在的 code 会话
// 必须能切回 work 并写会话日志（迁移路径有测试）。
func TestModeCommandQueryRefusesCodeAndMigratesLegacy(t *testing.T) {
	s := securityFixture(t)
	ev := securityEvent("1", "10", "/mode")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/mode 应被命令处理器接管")
	}
	query := nextReply(t, s)
	if !strings.Contains(query, "当前模式: work") || !strings.Contains(query, "spawn_subagent") {
		t.Fatalf("查询回复缺少当前模式/迁移说明: %q", query)
	}

	ev = securityEvent("1", "10", "/mode code")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/mode code 应被处理")
	}
	refused := nextReply(t, s)
	if !strings.Contains(refused, "移交子代理") || !strings.Contains(refused, "spawn_subagent") {
		t.Fatalf("code 入口应给出迁移说明: %q", refused)
	}
	if got := sessionModeOf(t, s, "10"); got == ModeCode {
		t.Fatalf("session.mode = %q，不得新进入 code", got)
	}

	// 模拟 B18 之前的遗留会话：直接写入 code，再用 /mode work 退出。
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	ev = securityEvent("1", "10", "/mode work")
	s.handleCommands(context.Background(), s.bot, ev, true)
	backReply := nextReply(t, s)
	if !strings.Contains(backReply, "工作模式") || !strings.Contains(backReply, "旧模式: code") {
		t.Fatalf("遗留 code 会话应能切回 work: %q", backReply)
	}
	if got := sessionModeOf(t, s, "10"); got != ModeWork {
		t.Fatalf("session.mode = %q, want work", got)
	}
	ses, err = s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	foundLog := false
	for _, msg := range ses.Messages {
		if strings.Contains(msg.Content, "[模式切换] code → work") {
			foundLog = true
		}
	}
	if !foundLog {
		t.Fatal("切回 work 未写入会话日志")
	}
}

func TestModeCommandLockedAndInvalid(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ModeLocked = core.ModeLockedGroups{"10"}

	// 锁定群从遗留 code 切回 work 也必须被拒绝。
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	ev := securityEvent("1", "10", "/mode work")
	s.handleCommands(context.Background(), s.bot, ev, true)
	locked := nextReply(t, s)
	if !strings.Contains(locked, "锁定") {
		t.Fatalf("锁定群应拒绝切换: %q", locked)
	}
	if got := sessionModeOf(t, s, "10"); got != ModeCode {
		t.Fatalf("锁定群不应改变模式，got %q", got)
	}

	ev = securityEvent("1", "10", "/mode turbo")
	s.handleCommands(context.Background(), s.bot, ev, true)
	invalid := nextReply(t, s)
	if !strings.Contains(invalid, "未知模式") {
		t.Fatalf("非法值应提示未知模式: %q", invalid)
	}
}

func findTool(t *testing.T, s *Service, name string) Tool {
	t.Helper()
	for _, tool := range s.toolsSnapshot() {
		if tool.Function.Name == name {
			return tool
		}
	}
	t.Fatalf("未找到工具 %s", name)
	return Tool{}
}

// B18: 工具不能再把主会话切进 code；但仍要保留“切回 work 返回旧模式并写日志”
// 的审计能力，所以用遗留 code 会话验证这条路径。
func TestSwitchModeToolRefusesCodeAndMigratesLegacy(t *testing.T) {
	s := securityFixture(t)
	tool := findTool(t, s, "switch_mode")
	if tool.Risk != RiskLow {
		t.Fatalf("switch_mode 风险 = %v, want low", tool.Risk)
	}
	ctx := core.WithEvent(context.Background(), securityEvent("1", "10", "帮我修一下构建"))
	result, err := tool.Callback(ctx, map[string]interface{}{"mode": "code", "reason": "修构建"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "移交子代理") || !strings.Contains(result, "spawn_subagent") {
		t.Fatalf("工具必须拒绝 code 并给出迁移说明: %q", result)
	}
	if got := sessionModeOf(t, s, "10"); got == ModeCode {
		t.Fatal("工具不得把会话切进 code")
	}

	// 遗留 code 会话切回 work：保留旧模式与日志断言。
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	result, err = tool.Callback(ctx, map[string]interface{}{"mode": "work", "reason": "退出代码模式"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "code → work") || !strings.Contains(result, "旧模式: code") {
		t.Fatalf("工具结果必须带旧模式: %q", result)
	}
	if !strings.Contains(result, "告知用户") {
		t.Fatalf("工具结果必须要求模型告知用户: %q", result)
	}
	ses, err = s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if ses.Mode != ModeWork {
		t.Fatalf("session.mode = %q, want work", ses.Mode)
	}
	foundLog := false
	for _, msg := range ses.Messages {
		if strings.Contains(msg.Content, "[模式切换] code → work") {
			foundLog = true
		}
	}
	if !foundLog {
		t.Fatal("切换事件未写入会话日志")
	}
}

func TestSwitchModeToolRejectedWhenLocked(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ModeLocked = core.ModeLockedGroups{"10"}
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	tool := findTool(t, s, "switch_mode")
	ctx := core.WithEvent(context.Background(), securityEvent("1", "10", "切工作模式"))
	result, err := tool.Callback(ctx, map[string]interface{}{"mode": "work", "reason": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "拒绝") || !strings.Contains(result, "锁定") {
		t.Fatalf("锁定群应直接拒绝: %q", result)
	}
	if got := sessionModeOf(t, s, "10"); got != ModeCode {
		t.Fatalf("锁定群不应改变模式，got %q", got)
	}
}
