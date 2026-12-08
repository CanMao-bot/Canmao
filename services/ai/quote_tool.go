package ai

import (
	"context"
	"fmt"
	"log"
	"time"

	"gobot/core"
)

// quoteTextMaxLen 注入上下文的引用文本最大长度
const quoteTextMaxLen = 500

// registerViewMessageTool 注册按消息ID查看近期消息内容的工具。
// 平台不提供按 ID 取消息的接口, 只能查看机器人收到或发送过且仍在缓存中的消息。
func (s *Service) registerViewMessageTool() {
	t := NewTool("view_message", "按消息ID查看一条近期消息(引用消息或聊天记录中的消息)的内容, 返回发送者和文本(图片记为[图片])。只能查看机器人收到或发送过、仍在缓存中的消息。",
		map[string]*ToolParam{
			"message_id": {Type: "string", Description: "消息ID"},
		}, []string{"message_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			id := strArg(args, "message_id")
			if id == "" {
				return "错误: 请提供有效的 message_id", nil
			}
			info, err := s.bot.GetMessage(id)
			if err != nil {
				return "获取消息失败: " + err.Error(), nil
			}
			name := info.Nickname
			if name == "" {
				name = info.UserID
			}
			when := time.Unix(info.Time, 0).Format("2006-01-02 15:04:05")
			return fmt.Sprintf("%s(%s) 于 %s: %s", name, info.UserID, when, segmentsText(info.Message)), nil
		})
	t.Risk = RiskLow
	s.tools = append(s.tools, t)
}

// segmentsText 提取消息段可读文本(text 拼接, 媒体记为对应标记)
func segmentsText(segs []core.Segment) string {
	out := ""
	for _, seg := range segs {
		switch seg.Type {
		case "text":
			out += segmentText(seg)
		case "at":
			if name, _ := seg.Data["name"].(string); name != "" {
				out += "@" + name
			}
		case "image":
			out += "[图片]"
		case "record":
			out += "[语音]"
		case "video":
			out += "[视频]"
		case "file":
			name, _ := seg.Data["name"].(string)
			out += "[文件:" + name + "]"
		}
	}
	return out
}

func segmentText(seg core.Segment) string {
	text, _ := seg.Data["text"].(string)
	return text
}

// fetchQuote 返回被引用消息的展示文本和图片 data URI, 供当前模型直接识图。
func (s *Service) fetchQuote(replyID string) (string, []string) {
	info, err := s.bot.GetMessage(replyID)
	if err != nil {
		log.Printf("[ai] 获取引用消息失败: %v", err)
		return "", nil
	}
	text := segmentsText(info.Message)
	if info.RawMessage != "" {
		text = info.RawMessage
	}
	if r := []rune(text); len(r) > quoteTextMaxLen {
		text = string(r[:quoteTextMaxLen]) + "..."
	}
	name := info.Nickname
	if name == "" {
		name = info.UserID
	}
	imgs := extractImageDataURLs(&core.Event{Message: info.Message})
	return fmt.Sprintf("[引用消息] %s(%s): %s", name, info.UserID, text), imgs
}

// memberName 获取群成员显示名; 平台未提供时退化为成员标识。
func (s *Service) memberName(groupID, userID string) string {
	gac, ok := s.bot.Sender.(core.GroupAdminClient)
	if !ok {
		return userID
	}
	info, err := gac.GetGroupMemberInfo(groupID, userID)
	if err != nil {
		return userID
	}
	if nick, _ := info["nickname"].(string); nick != "" {
		return nick
	}
	return userID
}
