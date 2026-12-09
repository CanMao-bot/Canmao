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
func (s *plainTestSender) SendPrivateMsg(string, []core.Segment) error       { return nil }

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

type shapeTestSender struct {
	*transportTestSender
	shape core.SendShape
}

func (s *shapeTestSender) DescribeSendShape() core.SendShape { return s.shape }

// 发送形态事实与“实测优先于推断”纪律必须进入最终 prompt, 且只出现一次。
func TestRuntimeSelfDescriptionIncludesSendShapeAndProbeDiscipline(t *testing.T) {
	svc, _ := selfDescriptionService(t, &shapeTestSender{
		transportTestSender: &transportTestSender{kind: "QQ 官方机器人开放平台 SDK (botgo)"},
		shape: core.SendShape{
			MarkdownOff:       true,
			MarkdownOffCode:   40034127,
			ButtonsRenderable: false,
			ButtonsNote:       "keyboard 报文平台返回 200，但客户端不渲染（docs/qq-realdevice-probe.md §11）",
		},
	})
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	for _, want := range []string{
		"发送形态: markdown=不可用（已因错误码 40034127 降级",
		"按钮=不可用",
		"keyboard 报文平台返回 200，但客户端不渲染",
		"平台能力与自身链路的结论只能来自实测证据或本段自述，不得由接口列表缺失或进程扫描推断",
		"qq_list_actions 里没有某个动作，不等于平台不支持",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("最终 prompt 缺少发送形态/纪律 %q", want)
		}
	}
	if n := strings.Count(prompt, "只能来自实测证据或本段自述"); n != 1 {
		t.Fatalf("纪律条款应只出现一次, got %d", n)
	}
}

func TestRuntimeSelfDescriptionReportsMarkdownUsable(t *testing.T) {
	svc, _ := selfDescriptionService(t, &shapeTestSender{
		transportTestSender: &transportTestSender{kind: "SDK"},
		shape:               core.SendShape{MarkdownUsable: true},
	})
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt, "markdown=可尝试（本进程未降级）") {
		t.Fatalf("markdown 可用时自述错误: %q", prompt)
	}
	if !strings.Contains(prompt, "按钮=不可用") {
		t.Fatal("未声明按钮可渲染时应明确说不可用")
	}
}

// 适配层没有声明发送形态时, 自述必须明说“未声明”, 而不是让模型猜。
func TestRuntimeSelfDescriptionDoesNotGuessSendShape(t *testing.T) {
	svc, _ := selfDescriptionService(t, &plainTestSender{})
	prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt, "发送形态: 未声明（不要猜测）") {
		t.Fatalf("未声明发送形态时自述错误: %q", prompt)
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
