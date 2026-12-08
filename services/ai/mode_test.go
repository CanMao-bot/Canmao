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

func TestModeCommandQuerySwitchAndPersist(t *testing.T) {
	s := securityFixture(t)
	ev := securityEvent("1", "10", "/mode")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/mode 应被命令处理器接管")
	}
	query := nextReply(t, s)
	if !strings.Contains(query, "当前模式: work") || !strings.Contains(query, "code") {
		t.Fatalf("查询回复缺少当前模式/可用模式: %q", query)
	}

	ev = securityEvent("1", "10", "/mode code")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/mode code 应被处理")
	}
	switchReply := nextReply(t, s)
	if !strings.Contains(switchReply, "代码模式") || !strings.Contains(switchReply, "旧模式: work") {
		t.Fatalf("切换反馈不完整: %q", switchReply)
	}
	if got := sessionModeOf(t, s, "10"); got != ModeCode {
		t.Fatalf("session.mode = %q, want code", got)
	}

	ev = securityEvent("1", "10", "/mode work")
	s.handleCommands(context.Background(), s.bot, ev, true)
	backReply := nextReply(t, s)
	if !strings.Contains(backReply, "工作模式") || !strings.Contains(backReply, "旧模式: code") {
		t.Fatalf("切回反馈不完整: %q", backReply)
	}
	if got := sessionModeOf(t, s, "10"); got != ModeWork {
		t.Fatalf("session.mode = %q, want work", got)
	}
}

func TestModeCommandLockedAndInvalid(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ModeLocked = core.ModeLockedGroups{"10"}

	ev := securityEvent("1", "10", "/mode code")
	s.handleCommands(context.Background(), s.bot, ev, true)
	locked := nextReply(t, s)
	if !strings.Contains(locked, "锁定") {
		t.Fatalf("锁定群应拒绝切换: %q", locked)
	}
	if got := sessionModeOf(t, s, "10"); got == ModeCode {
		t.Fatal("锁定群不应改变模式")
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

func TestSwitchModeToolReturnsOldModeAndLogs(t *testing.T) {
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
	if !strings.Contains(result, "work → code") || !strings.Contains(result, "旧模式: work") {
		t.Fatalf("工具结果必须带旧模式: %q", result)
	}
	if !strings.Contains(result, "告知用户") {
		t.Fatalf("工具结果必须要求模型告知用户: %q", result)
	}
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if ses.Mode != ModeCode {
		t.Fatalf("session.mode = %q, want code", ses.Mode)
	}
	foundLog := false
	for _, msg := range ses.Messages {
		if strings.Contains(msg.Content, "[模式切换] work → code") {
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
	tool := findTool(t, s, "switch_mode")
	ctx := core.WithEvent(context.Background(), securityEvent("1", "10", "切代码模式"))
	result, err := tool.Callback(ctx, map[string]interface{}{"mode": "code", "reason": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "拒绝") || !strings.Contains(result, "锁定") {
		t.Fatalf("锁定群应直接拒绝: %q", result)
	}
	if got := sessionModeOf(t, s, "10"); got == ModeCode {
		t.Fatal("锁定群不应改变模式")
	}
}