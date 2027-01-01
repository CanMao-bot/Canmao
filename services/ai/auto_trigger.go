package ai

import (
	"gobot/core"
)

const groupAutoTriggerMarker = "[群聊自动触发·非@]"

// groupAutoTriggered 判断本轮群消息是否不是直接 @ 触发，而是按概率触发的旁听轮。
// 这类轮次允许主 agent 只输出 [SILENT] 保持安静，由模型自己决定是否发言。
func (s *Service) groupAutoTriggered(ev *core.Event) bool {
	if s == nil || ev == nil || !ev.IsGroup() {
		return false
	}
	g, err := s.groupAISettings(ev.GroupID)
	if err != nil {
		return false
	}
	mention, _ := s.groupTriggers(g)
	if mention {
		return false
	}
	return !ev.IsMentioned(s.selfMemberID(ev.GroupID))
}

func autoTriggerNote() string {
	return groupAutoTriggerMarker + "\n" +
		"这条群消息没有 @ 你，是系统按概率给你的旁听机会，不是直接提问。你可以自己决定：\n" +
		"- 想接话：像群里正常人一样自然回应（或正常使用工具），系统会正常发送。\n" +
		"- 不想接话：只输出 [SILENT]（仅这六个字符，不要加任何解释、括号或标点），系统不会发送任何内容。\n" +
		"禁止把“（不插话）”“（不回复）”“（收到）”“（继续待命）”之类的括号旁白、状态说明当成回复发出去；也不要为了显得活跃而硬接话、玩梗、追问或复读。"
}
