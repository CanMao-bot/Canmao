package ai

import (
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/session"
)

type transportTestSender struct {
	kind    string
	sandbox bool
	sent    []string
}

func (s *transportTestSender) SendGroupMsg(groupID, userID string, msg []core.Segment) error {
	s.sent = append(s.sent, groupID)
	return nil
}

func (s *transportTestSender) SendPrivateMsg(userID string, msg []core.Segment) error {
	s.sent = append(s.sent, userID)
	return nil
}

func (s *transportTestSender) DescribeTransport() core.TransportInfo {
	return core.TransportInfo{Kind: s.kind, Sandbox: s.sandbox}
}

// 只实现 core.Sender, 不声明接入方式。
type plainTestSender struct{}

func (s *plainTestSender) SendGroupMsg(string, string, []core.Segment) error { return nil }
func (s *plainTestSender) SendPrivateMsg(string, []core.Segment) error      { return nil }

func selfDescriptionService(t *testing.T, sender core.Sender) (*Service, *core.Config) {
	t.Helper()
	enabled := true
	cfg := &core.Config{
		Bot:       core.BotConfig{Name: "小炎", TimezoneName: "Asia/Shanghai"},
		QQBot:     core.QQBotConfig{Sandbox: true},
		Data:      core.DataConfig{Dir: t.TempDir()},
		Workspace: core.WorkspaceConfig{Enabled: &enabled, Dir: t.TempDir()},
		AI:        core.AIConfig{ModeDefault: ModeWork, Model: "test-model"},
	}
	bot := core.NewBot(cfg)
	t.Cleanup(bot.Shutdown)
	bot.SetSender(sender)
	svc := &Service{cfg: cfg, bot: bot, now: func() time.Time {
		return time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	}}
	return svc, cfg
}

func TestRuntimeSelfDescriptionUsesProgramFacts(t *testing.T) {
	svc, _ := selfDescriptionService(t, &transportTestSender{kind: "QQ 官方机器人开放平台 SDK (botgo)", sandbox: true})

	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	for _, want := range []string{
		"=== 运行时自述（程序事实，不是推断）===",
		"接入方式: QQ 官方机器人开放平台 SDK (botgo)；沙箱环境",
		"模型: provider=config, 默认模型=test-model",
		"工作目录:",
		"数据目录:",
		"工作区: 已启用",
		"当前会话: 群聊",
		"只能依据本段回答",
		"不要用 run_command 的进程列表",
		"napcat/node",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("运行时自述缺少 %q", want)
		}
	}

	private := svc.systemPrompt(&session.Session{Mode: ModeWork, UserID: "U1"})
	if !strings.Contains(private, "当前会话: 私聊") {
		t.Fatal("私聊会话未标记为私聊")
	}
}

// 适配层没有声明接入方式时, 自述必须明说“未声明”, 而不是让模型猜。
func TestRuntimeSelfDescriptionDoesNotGuessTransport(t *testing.T) {
	svc, _ := selfDescriptionService(t, &plainTestSender{})
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt, "接入方式: 未声明（不要猜测）") {
		t.Fatalf("未声明接入方式时自述错误: %q", prompt)
	}
}

// 关闭工作区时自述必须如实说未启用。
func TestRuntimeSelfDescriptionReportsWorkspaceDisabled(t *testing.T) {
	svc, cfg := selfDescriptionService(t, &transportTestSender{kind: "SDK", sandbox: false})
	disabled := false
	cfg.Workspace.Enabled = &disabled
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt, "工作区: 未启用") {
		t.Fatal("工作区关闭时自述仍称已启用")
	}
	if !strings.Contains(prompt, "正式环境") {
		t.Fatal("沙箱关闭时未标记正式环境")
	}
}