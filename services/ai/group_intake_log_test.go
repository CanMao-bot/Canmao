package ai

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

func captureServiceLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

func groupContextLogLines(logged string) []string {
	var out []string
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, "[ai] group_msg_context") {
			out = append(out, line)
		}
	}
	return out
}

// B17 ④: 每条进入 AI 层的群消息都必须留下 stored 判定, 包括"群 bot 未启用"
// 和"群 AI 未启用"这两个早退分支。旧代码只在群 AI 已启用时打这一行, 真机上
// 看起来像"收到了但没进上下文"的观测缺口。
func TestGroupMessageContextLogsEveryAIBranch(t *testing.T) {
	s := groupPolicyFixture(t)

	// 分支 1: 群 bot 未启用(99 从未 SetGroupBot)。
	buf := captureServiceLog(t)
	if s.Handle(context.Background(), s.bot, securityEvent("3", "99", "GROUP-OFF-BODY")) {
		t.Fatal("群 bot 未启用时不应处理普通消息")
	}
	lines := groupContextLogLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("群 bot 未启用分支应恰好一行 group_msg_context, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "stored=false") || !strings.Contains(lines[0], "reason=group_bot_disabled") {
		t.Fatalf("群 bot 未启用分支判定不对: %s", lines[0])
	}
	if strings.Contains(lines[0], "GROUP-OFF-BODY") {
		t.Fatal("日志必须打印正文")
	}

	// 分支 2: 群 bot 已启用但群 AI 未启用。
	buf.Reset()
	if s.Handle(context.Background(), s.bot, securityEvent("3", "10", "GROUP-AI-OFF-BODY")) {
		t.Fatal("群 AI 未启用时不应处理普通消息")
	}
	lines = groupContextLogLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("群 AI 未启用分支应恰好一行 group_msg_context, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "stored=false") || !strings.Contains(lines[0], "reason=group_ai_disabled") {
		t.Fatalf("群 AI 未启用分支判定不对: %s", lines[0])
	}
	if strings.Contains(lines[0], "GROUP-AI-OFF-BODY") {
		t.Fatal("日志必须打印正文")
	}

	// 分支 3: 群 AI 已启用且只响应 @, 普通群消息进上下文但不触发回复。
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai mention on"))
	buf.Reset()
	if s.Handle(context.Background(), s.bot, securityEvent("3", "10", "GROUP-AI-ON-BODY")) {
		t.Fatal("未 @ 的群消息不应触发回复(shouldRespond 不许放宽)")
	}
	lines = groupContextLogLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("群 AI 已启用分支应恰好一行 group_msg_context, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "stored=true") || !strings.Contains(lines[0], "reason=recorded") {
		t.Fatalf("群 AI 已启用分支判定不对: %s", lines[0])
	}
	if !strings.Contains(lines[0], "mentioned=false") {
		t.Fatalf("日志缺少 mentioned 判定: %s", lines[0])
	}
	if strings.Contains(lines[0], "GROUP-AI-ON-BODY") {
		t.Fatal("日志必须打印正文")
	}
}

// 空正文/命令不会进 recent 缓冲, stored=false 的原因要能区分于"群 AI 未启用"。
func TestGroupMessageContextLogsNotRecordedReason(t *testing.T) {
	s := groupPolicyFixture(t)
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai mention on"))
	buf := captureServiceLog(t)

	// 空正文: 群 AI 已启用, 但 recordGroupMsgFrom 拒绝入库。
	if s.Handle(context.Background(), s.bot, securityEvent("3", "10", "")) {
		t.Fatal("空正文不应触发回复")
	}
	lines := groupContextLogLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("应恰好一行 group_msg_context, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "stored=false") || !strings.Contains(lines[0], "reason=not_recorded") {
		t.Fatalf("未入库分支判定不对: %s", lines[0])
	}

	// 控制命令: 不应当作聊天内容入库。
	buf.Reset()
	if !s.Handle(context.Background(), s.bot, securityEvent("1", "10", "/ai status")) {
		t.Fatal("/ai status 应被控制层处理")
	}
	lines = groupContextLogLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("控制命令应恰好一行 group_msg_context, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "stored=false") || !strings.Contains(lines[0], "reason=control") {
		t.Fatalf("控制命令分支判定不对: %s", lines[0])
	}
}