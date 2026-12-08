package ai

import (
	"context"
	"fmt"
	"strings"

	"gobot/core"
)

// registerModeTool 注册 switch_mode：允许模型自己切换会话模式。
// 返回旧模式便于审计；切换写入会话日志；锁定群直接拒绝。
func (s *Service) registerModeTool() {
	t := NewTool("switch_mode",
		"切换当前会话模式。work=正常聊天与答疑；code=集中写代码、跑构建测试，群聊插话与主动搭话会静音。仅在任务确实进入或离开代码工作时使用。切换成功后必须在最终回复里用一句话告知用户；配置了 ai.mode_locked 的群会被直接拒绝。",
		map[string]*ToolParam{
			"mode":   {Type: "string", Description: "目标模式: work 或 code"},
			"reason": {Type: "string", Description: "简短原因，写入会话日志便于审计"},
		}, []string{"mode"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			ev := core.EventFrom(ctx)
			if ev == nil {
				return "", errNoEvent
			}
			mode, ok := normalizeModeName(strArg(args, "mode"))
			if !ok {
				return "未知模式: " + strArg(args, "mode") + "。可用: work / code", nil
			}
			if ev.IsGroup() && s.modeLocked(ev.GroupID) {
				return "模式切换被拒绝: " + errModeLocked.Error(), nil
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
