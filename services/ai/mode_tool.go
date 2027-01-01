package ai

import (
	"context"
	"fmt"
	"strings"

	"gobot/core"
)

// registerModeTool 注册 switch_mode：允许模型切换会话模式。
//
// B18 起主会话只保留 work：code 已移交子代理，工具对 code 返回迁移说明，
// 不再改会话状态。切回 work 仍正常写会话日志；锁定群直接拒绝。
func (s *Service) registerModeTool() {
	t := NewTool("switch_mode",
		"切换当前会话模式。主会话只有 work（正常聊天与答疑）；code 模式已移交子代理，需要写代码/跑构建时调用 spawn_subagent 并把 prompt 设为 code，不要用本工具。配置了 ai.mode_locked 的群会被直接拒绝。",
		map[string]*ToolParam{
			"mode":   {Type: "string", Description: "目标模式: work；code 已废弃，会被拒绝并返回迁移说明", Enum: []string{"work", "code"}},
			"reason": {Type: "string", Description: "简短原因，写入会话日志便于审计"},
		}, []string{"mode"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			ev := core.EventFrom(ctx)
			if ev == nil {
				return "", errNoEvent
			}
			mode, ok := normalizeModeName(strArg(args, "mode"))
			if !ok {
				return "未知模式: " + strArg(args, "mode") + "。可用: work（code 已移交子代理）", nil
			}
			if ev.IsGroup() && s.modeLocked(ev.GroupID) {
				return "模式切换被拒绝: " + errModeLocked.Error(), nil
			}
			if mode == ModeCode {
				return "模式切换被拒绝: " + errCodeModeRetired.Error(), nil
			}
			scope, gid, uid := s.sessionScope(ev)
			ses, err := s.session.GetCurrent(scope, gid, uid, "")
			if err != nil || ses == nil {
				return "读取会话失败: " + errString(err), nil
			}
			reason := strings.TrimSpace(strArg(args, "reason"))
			old, err := s.applyMode(ev, ses, mode, reason, "tool")
			if err != nil {
				return "模式切换失败: " + err.Error(), nil
			}
			if old == mode {
				return fmt.Sprintf("当前已经是%s（旧模式: %s），无需切换。", modeLabel(mode), old), nil
			}
			return fmt.Sprintf("已切换模式: %s → %s（旧模式: %s，原因: %s）。%s。\n请在本次回复中用一句话告知用户模式已切换，不要展开解释。",
				old, mode, old, reasonOrNone(reason), modeNotice(mode)), nil
		})
	t.Risk = RiskLow
	s.tools = append(s.tools, t)
}

func reasonOrNone(reason string) string {
	if reason == "" {
		return "未说明"
	}
	return reason
}
