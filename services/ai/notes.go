package ai

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"gobot/core"
	"gobot/services/autonote"
	"gobot/store/session"
)

// noteModel 是自动笔记的模型适配器：走 memory.auto_model 指定的独立小模型，
// 并且不继承主对话的 reasoning_effort / thinking 档位，避免后台任务按大模型
// 高推理档计费。
type noteModel struct{ svc *Service }

func (m noteModel) Complete(ctx context.Context, system, user string) (string, error) {
	if m.svc == nil || m.svc.client == nil {
		return "", fmt.Errorf("模型未配置")
	}
	if model := strings.TrimSpace(m.svc.cfg.Memory.AutoModel); model != "" {
		ctx = WithModelOverride(ctx, model)
	}
	ctx = WithReasoningEffort(ctx, "") // 空串 = 不发送 reasoning_effort
	ctx = WithoutThinking(ctx)         // 后台任务不启用 thinking
	// 自动笔记是后台辅助调用，单独成桶。
	ctx = WithUsageCategory(ctx, core.UsageCategoryAux+"note")
	msg, err := m.svc.client.Complete(ctx, []Message{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, nil)
	if err != nil {
		return "", err
	}
	return msg.TextContent(), nil
}

// SetNotes 注入自动笔记服务（memory.enabled 时由 main 装配）。
func (s *Service) SetNotes(svc *autonote.Service) {
	s.notes = svc
	if svc != nil {
		svc.SetModel(noteModel{s})
	}
}

// noteScope 与 sessionScope 完全一致：merged 群是全群一个作用域，
// separate 群再按用户拆分，私聊按用户。这样笔记的可见范围不会比会话更宽。
func (s *Service) noteScope(ev *core.Event) autonote.Scope {
	scope, gid, uid := s.sessionScope(ev)
	return autonote.Scope{Kind: scope, GroupID: gid, UserID: uid}
}

func noteMessages(msgs []session.Message) []autonote.Message {
	out := make([]autonote.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, autonote.Message{Role: m.Role, Content: m.Content, Time: m.Time})
	}
	return out
}

// scheduleAutoNote 只做一次会话读取 + 非阻塞入队；模型调用全部发生在 autonote
// 的独立 worker 里。调用点已经在回复发送之后，所以主链路不等它。
func (s *Service) scheduleAutoNote(ctx context.Context, ev *core.Event, ses *session.Session) {
	if s.notes == nil || !s.notes.Enabled() || ses == nil {
		return
	}
	fresh, err := s.session.Get(ses.ID)
	if err != nil {
		log.Printf("[ai] 自动笔记读取会话失败: %v", err)
		return
	}
	s.notes.Observe(autonote.Request{
		Scope:     s.noteScope(ev),
		SessionID: fresh.ID,
		Messages:  noteMessages(fresh.Messages),
	})
}

// handleNoteCommand 是人工触发入口，与自动路径共用 autonote.Process：
// 同一套水位、跳过判据与写文件逻辑，只是这里同步等结果并回复用户。
func (s *Service) handleNoteCommand(ctx context.Context, bot *core.Bot, ev *core.Event) bool {
	if s.notes == nil {
		bot.Reply(ev, "文件记忆未启用（memory.enabled / memory.files_dir）。")
		return true
	}
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetCurrent(scope, gid, uid, defaultSessionTitle(ev))
	if err != nil {
		bot.Reply(ev, "无法读取当前会话: "+err.Error())
		return true
	}
	runCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, err := s.notes.DistillNow(runCtx, autonote.Request{
		Scope:     s.noteScope(ev),
		SessionID: ses.ID,
		Messages:  noteMessages(ses.Messages),
		Manual:    true,
	})
	if err != nil {
		bot.Reply(ev, "生成笔记失败: "+err.Error())
		return true
	}
	if !res.Wrote {
		bot.Reply(ev, "没有生成笔记: "+noteSkipText(res.Reason))
		return true
	}
	bot.Reply(ev, fmt.Sprintf("已写入笔记 %s\n%s", res.Path, res.Index))
	return true
}

func noteSkipText(reason string) string {
	switch {
	case strings.HasPrefix(reason, "model_skip"):
		return "对话没有值得长期保留的新事实"
	case reason == "below_interval":
		return "这段对话已经在之前的笔记里"
	case reason == "no_new_messages":
		return "没有新的对话内容"
	case reason == "history_compacted":
		return "历史刚被压缩，已重新对齐，稍后继续"
	case reason == "no_user_messages":
		return "没有用户发言"
	case reason == "too_short", reason == "chit_chat", reason == "no_new_facts":
		return "信息量太低（纯闲聊/表情/单字回复）"
	case reason == "duplicate":
		return "这段对话已经生成过笔记"
	}
	return reason
}
