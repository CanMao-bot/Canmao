package ai

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"gobot/core"
	"gobot/store/session"
)

// 会话模式。默认 work；code 需要显式切换。
const (
	ModeWork = "work"
	ModeCode = "code"
)

var errModeLocked = errors.New("本群已锁定模式(ai.mode_locked)，不能通过命令或工具切换")

// normalizeModeName 归一化并校验模式名。
func normalizeModeName(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case ModeWork:
		return ModeWork, true
	case ModeCode:
		return ModeCode, true
	default:
		return "", false
	}
}

func modeLabel(mode string) string {
	if mode == ModeCode {
		return "代码模式"
	}
	return "工作模式"
}

// modeNotice 是切换后给用户的一句话说明。
func modeNotice(mode string) string {
	if mode == ModeCode {
		return "现在优先跑构建/测试，群聊插话与主动搭话已静音"
	}
	return "恢复正常聊天与插话"
}

func (s *Service) defaultMode() string {
	if mode, ok := normalizeModeName(s.cfg.AI.ModeDefault); ok {
		return mode
	}
	return ModeWork
}

// modeForSession 读取会话模式；未设置或非法时回退到配置默认值。
func (s *Service) modeForSession(ses *session.Session) string {
	if ses != nil {
		if mode, ok := normalizeModeName(ses.Mode); ok {
			return mode
		}
	}
	return s.defaultMode()
}

// groupMode 返回群合并会话的模式。用于群级行为（插话/主动搭话）。
func (s *Service) groupMode(groupID string) string {
	if groupID == "" {
		return s.defaultMode()
	}
	ses, err := s.session.Lookup("group", groupID, "")
	if err != nil || ses == nil {
		return s.defaultMode()
	}
	return s.modeForSession(ses)
}

// proactiveChatAllowed 代码模式下关闭心情插话与主动搭话。
func (s *Service) proactiveChatAllowed(groupID string) bool {
	return s.groupMode(groupID) != ModeCode
}

func (s *Service) modeLocked(groupID string) bool {
	if groupID == "" {
		return false
	}
	for _, id := range s.cfg.AI.ModeLocked {
		if strings.TrimSpace(id) == groupID {
			return true
		}
	}
	return false
}

// applyMode 持久化模式切换并写入会话日志。返回旧模式便于审计。
// 同一个模式重复切换不会产生新日志。
func (s *Service) applyMode(ev *core.Event, ses *session.Session, mode, reason, source string) (string, error) {
	normalized, ok := normalizeModeName(mode)
	if !ok {
		return "", fmt.Errorf("未知模式 %q（可用: work, code）", mode)
	}
	if ses == nil {
		return "", errors.New("会话不存在")
	}
	if ev != nil && ev.IsGroup() && s.modeLocked(ev.GroupID) {
		return "", errModeLocked
	}
	old := s.modeForSession(ses)
	if old == normalized {
		return old, nil
	}
	if err := s.session.SetMode(ses.ID, normalized); err != nil {
		return old, err
	}
	ses.Mode = normalized

	entry := fmt.Sprintf("[模式切换] %s → %s 来源:%s", old, normalized, source)
	if reason != "" {
		entry += " 原因: " + reason
	}
	log.Printf("[ai] mode_switch old=%s new=%s source=%s group=%s user=%s", old, normalized, source, evGroup(ev), evUser(ev))
	if err := s.session.Append(ses.ID, []session.Message{{Role: "system", Content: entry, Time: time.Now().Unix()}}, s.cfg.AI.MaxHistory); err != nil {
		// 模式已经生效；日志失败必须显式记录，不能静默吞掉。
		log.Printf("[ai] WARN 模式切换写入会话日志失败: %v", err)
	}
	return old, nil
}

func evGroup(ev *core.Event) string {
	if ev == nil {
		return ""
	}
	return ev.GroupID
}

func evUser(ev *core.Event) string {
	if ev == nil {
		return ""
	}
	return ev.UserID
}

type sessionModeKey struct{}

// WithSessionMode 把当前会话模式放进 context，供工具（如 run_command）读取。
func WithSessionMode(ctx context.Context, mode string) context.Context {
	return context.WithValue(ctx, sessionModeKey{}, mode)
}

// ModeFromContext 返回当前请求的会话模式；未知时返回空串。
func ModeFromContext(ctx context.Context) string {
	if mode, ok := ctx.Value(sessionModeKey{}).(string); ok {
		return mode
	}
	return ""
}
