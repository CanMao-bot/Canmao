package ai

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/store/session"
)

// 会话模式。默认 work；code 是 B18 之前的遗留模式，只保留读取与退出路径，
// 主会话不再新进入 code（代码任务移交子代理）。
const (
	ModeWork = "work"
	ModeCode = "code"
)

var errModeLocked = errors.New("本群已锁定模式(ai.mode_locked)，不能通过命令或工具切换")

// errCodeModeRetired 是 B18 的迁移路径：不删除 code 的读取/退出能力，
// 但拒绝新的进入，避免主会话再出现“代码模式”这个第二套执行语义。
var errCodeModeRetired = errors.New("code 模式已移交子代理：主会话不再切换 code。代码任务请调用 spawn_subagent 并把 prompt 设为 code（task_mode 用 normal 或 goal），已有 code 会话可用 /mode work 退出")

// codeLegacyWarned 让每个遗留 code 会话只提示一次，避免每轮刷日志。
var codeLegacyWarned sync.Map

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
		return "code 模式已移交子代理，这个会话是遗留状态；/mode work 可退出"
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
// 遗留 code 会话继续按 code 读回（提示词与静音行为不变），但只提示一次废弃。
func (s *Service) modeForSession(ses *session.Session) string {
	if ses != nil {
		if mode, ok := normalizeModeName(ses.Mode); ok {
			if mode == ModeCode {
				s.warnLegacyCode(ses)
			}
			return mode
		}
	}
	return s.defaultMode()
}

func (s *Service) warnLegacyCode(ses *session.Session) {
	if ses == nil || ses.ID == 0 {
		return
	}
	key := fmt.Sprintf("%p:%d", s, ses.ID)
	if _, loaded := codeLegacyWarned.LoadOrStore(key, true); loaded {
		return
	}
	log.Printf("[ai] WARN 会话 #%d 仍处于已废弃的 code 模式(遗留)；保持原静音与 code 提示词，/mode work 可退出；新代码任务请用 spawn_subagent(prompt=code)", ses.ID)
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

// proactiveChatAllowed 群内插话/主动搭话闸门。
//
// B18 重新定义（不是删除）：主会话不再新进入 code，所以这里的语义从
// “code 模式静音”变成“遗留 code 会话继续静音”。判定结果与 B18 之前逐位
// 相同，mode_behavior_test.go 与 legacy_code_migration_test.go 锁住这个行为。
func (s *Service) proactiveChatAllowed(groupID string) bool {
	return !legacyQuietMode(s.groupMode(groupID))
}

// legacyQuietMode 是静音的唯一判定依据。新代码任务走子代理，不会产生
// 新的静音会话；只有历史遗留的 Mode=code 会话命中。
func legacyQuietMode(mode string) bool {
	return mode == ModeCode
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
		return "", fmt.Errorf("未知模式 %q（可用: work）", mode)
	}
	// B18: 拒绝新的 code 进入，但保留读取遗留会话与切回 work 的能力。
	if normalized == ModeCode {
		return "", errCodeModeRetired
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
