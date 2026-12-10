package ai

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gobot/core"
	"gobot/store/session"
)

// runtimeSelfDescription 用程序事实回答“我自己跑在什么上面”:
// 接入方式来自适配层声明, 模型来自 provider 存储, 目录/工作区来自配置,
// 群聊/私聊来自当前会话。模型不允许用进程扫描推断自身架构。
func (s *Service) runtimeSelfDescription(ses *session.Session) string {
	var b strings.Builder
	b.WriteString("\n\n=== 运行时自述（程序事实，不是推断）===\n")

	// 接入方式: 只认适配层实现的事实接口; 没有声明就明说不知道。
	transport := "未声明（不要猜测）"
	if s.bot != nil {
		if describer, ok := s.bot.Sender.(core.TransportDescriber); ok {
			info := describer.DescribeTransport()
			transport = strings.TrimSpace(info.Kind)
			if transport == "" {
				transport = "未声明（不要猜测）"
			}
			env := "正式环境"
			if info.Sandbox {
				env = "沙箱环境"
			}
			transport += "；" + env
		}
	}
	b.WriteString("- 接入方式: " + transport + "\n")

	// 发送形态: markdown/按钮都是能力事实, 不能由接口清单或进程扫描推断。
	shape := "未声明（不要猜测）"
	if s.bot != nil {
		if reporter, ok := s.bot.Sender.(core.SendShapeReporter); ok {
			facts := reporter.DescribeSendShape()
			switch {
			case facts.MarkdownOff:
				shape = fmt.Sprintf("markdown=不可用（已因错误码 %d 降级，本进程后续走纯文本）", facts.MarkdownOffCode)
			case facts.MarkdownUsable:
				shape = "markdown=可尝试（本进程未降级）"
			default:
				shape = "markdown=不可用（本进程未声明可用）"
			}
			if facts.ButtonsRenderable {
				shape += "；按钮=可用"
			} else {
				shape += "；按钮=不可用"
				if note := strings.TrimSpace(facts.ButtonsNote); note != "" {
					shape += "（" + note + "）"
				}
			}
		}
	}
	b.WriteString("- 发送形态: " + shape + "\n")

	// 未 @ 的群消息: B17 真机修正后, 1<<25 只保证群消息事件通道, 是否推送
	// 未 @ 消息取决于管理端「接收所有消息」开关, 无法从 intent 单方面推断。
	// 只有本进程真的收到过(Received)才是硬证据; 否则就如实说未知。
	intake := "未知（适配层未声明，不要猜测）"
	if s.bot != nil {
		if reporter, ok := s.bot.Sender.(core.GroupIntakeReporter); ok {
			facts := reporter.DescribeGroupIntake()
			switch {
			case !facts.Declared:
				intake = "收不到（未声明群消息事件 intent；只会收到 @ 你的消息与单聊）"
			case facts.Received:
				intake = "收得到（本进程已实际收到过未 @ 的群消息）"
			case facts.Ready:
				intake = "未知（事件会话已就绪；全量群消息是否开启取决于管理端「接收所有消息」开关，需实际收到才能确认）"
			default:
				intake = "未知（事件会话尚未就绪，无法确认平台是否接受）"
			}
		}
	}
	b.WriteString("- 未 @ 的群消息: " + intake + "\n")

	// 模型: provider 名称与各组生效模型都是存储里的事实。
	providerName, defaultModel := "config", s.cfg.AI.Model
	models := map[string]string{}
	if s.models != nil {
		if p, err := s.models.CurrentProvider(); err == nil {
			providerName = p.Name
			if p.Model != "" {
				defaultModel = p.Model
			}
			models = s.models.EffectiveModels()
		}
	}
	if providerName == "" {
		providerName = "config"
	}
	if defaultModel == "" {
		defaultModel = "未配置"
	}
	b.WriteString(fmt.Sprintf("- 模型: provider=%s, 默认模型=%s", providerName, defaultModel))
	if len(models) > 0 {
		b.WriteString(fmt.Sprintf("（主人=%s, 管理员=%s, 普通成员=%s）",
			modelOr(models["master"], defaultModel),
			modelOr(models["admin"], defaultModel),
			modelOr(models["member"], defaultModel)))
	}
	b.WriteString("\n")
	mode := s.modeForSession(ses)
	// B15: 本行位于 system prompt 的固定前缀里，只能写“数字在哪查”，不能写数字。
	// 命中率与样本数每次调用/每 30 秒都在变，写进来会让每次请求都从这行开始分歧。
	b.WriteString("- 当前会话 mode: " + mode + "；缓存统计：" + s.usageSelfDescription() + "，不要凭记忆或印象报数字。\n")

	// 目录与工作区
	if cwd, err := os.Getwd(); err == nil {
		b.WriteString("- 工作目录: " + cwd + "\n")
	}
	dataDir := strings.TrimSpace(s.cfg.Data.Dir)
	if dataDir != "" {
		if abs, err := filepath.Abs(dataDir); err == nil {
			dataDir = abs
		}
		b.WriteString("- 数据目录: " + dataDir + "\n")
	} else {
		b.WriteString("- 数据目录: 未配置 data.dir（相对进程工作目录）\n")
	}
	if core.FeatureOn(s.cfg.Workspace.Enabled) {
		root := strings.TrimSpace(s.cfg.Workspace.Dir)
		if root == "" {
			if dataDir != "" {
				root = filepath.Join(dataDir, "workspaces")
			} else {
				root = "data/workspaces"
			}
		}
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		b.WriteString("- 工作区: 已启用（每群独立、私聊按用户隔离；根目录 " + root + "）\n")
	} else {
		b.WriteString("- 工作区: 未启用\n")
	}

	// 当前会话类型
	switch {
	case ses == nil:
		b.WriteString("- 当前会话: 未知\n")
	case ses.GroupID != "":
		b.WriteString("- 当前会话: 群聊\n")
	default:
		b.WriteString("- 当前会话: 私聊\n")
	}

	b.WriteString("\n涉及“我自己跑在什么上面 / 怎么连的 / 用什么模型 / 能不能发 markdown / 按钮是否可用”的问题，只能依据本段回答。" +
		"平台能力与自身链路的结论只能来自实测证据或本段自述，不得由接口列表缺失或进程扫描推断：" +
		"qq_list_actions 里没有某个动作，不等于平台不支持；实测端上不渲染的按钮，不能因为 HTTP 200 就宣称可用。" +
		"不要用 run_command 的进程列表（ps、tasklist 等）或机器上残留的 napcat/node 进程推断自身接入方式与架构；" +
		"那些进程与本 bot 的接入无关。")
	return b.String()
}

func modelOr(model, fallback string) string {
	if strings.TrimSpace(model) == "" {
		return fallback
	}
	return model
}
