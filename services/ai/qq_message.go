package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"gobot/core"
)

type qqMessageTarget struct{ groupID, userID string }

func isQQOutputTool(name string) bool { return name == "qq_send_message" }

func (t qqMessageTarget) isCurrent(ev *core.Event) bool {
	return ev != nil && ((ev.IsGroup() && t.groupID == ev.GroupID) ||
		(ev.IsPrivate() && t.groupID == "" && t.userID == ev.UserID))
}

// qqMessageTargetFor 解析消息目标: group_id 指定群, user_id 指定私聊,
// 两者只能提供一个有效标识, 均省略则发送到当前会话。
func qqMessageTargetFor(ev *core.Event, args map[string]interface{}) (qqMessageTarget, error) {
	if ev == nil || ev.UserID == "" {
		return qqMessageTarget{}, errNoEvent
	}
	var target qqMessageTarget
	if args != nil {
		target.groupID = strArg(args, "group_id")
		target.userID = strArg(args, "user_id")
	}
	_, hasGroup := args["group_id"]
	_, hasUser := args["user_id"]
	if (hasGroup && hasUser) || (hasGroup && target.groupID == "") || (hasUser && target.userID == "") {
		return qqMessageTarget{}, fmt.Errorf("group_id 与 user_id 只能提供一个有效标识, 均省略则发送到当前会话")
	}
	if !hasGroup && !hasUser {
		if ev.IsGroup() {
			target = qqMessageTarget{groupID: ev.GroupID}
		} else {
			target = qqMessageTarget{userID: ev.UserID}
		}
	}
	return target, nil
}

func (s *Service) authorizeQQMessage(ctx context.Context, args map[string]interface{}) error {
	ev := core.EventFrom(ctx)
	target, err := qqMessageTargetFor(ev, args)
	if err != nil {
		return err
	}
	if !target.isCurrent(ev) && s.cfg.Bot.MasterID != ev.UserID && !isAdmin(s.bot, ev.UserID) {
		return errNoPermission("仅主人或配置管理员可向其他会话发消息")
	}
	// A notification is not an alternate way to re-enable a disabled group's AI.
	if target.groupID != "" && !s.groupAIEnabled(target.groupID) {
		return fmt.Errorf("目标群 AI 未获主人开启或已关闭")
	}
	return nil
}

// Resident definitions cannot be shadowed or removed by request filtering or
// plugin replacement. The same definitions are used for inference and execution.
func (s *Service) withResidentTools(tools []Tool) []Tool {
	result := append([]Tool(nil), s.residentTools...)
	for _, t := range tools {
		resident := false
		for _, r := range s.residentTools {
			if t.Function.Name == r.Function.Name {
				resident = true
				break
			}
		}
		if !resident {
			result = append(result, t)
		}
	}
	return result
}

func (s *Service) newQQMessageTool() Tool {
	t := NewTool("qq_send_message", "常驻 QQ 输出：立即发送公开进度、阶段结果或普通消息，无需搜索接口，可在任务每轮调用。默认当前会话，无需额外审批；group_id 指定群、user_id 指定私聊，两者只能选一个，跨会话限主人/配置管理员并需审批，群须已开启 AI。耗时工具前先通知，避免重复最终答复。只发送公开文字，不发送内部思考或凭据。",
		map[string]*ToolParam{
			"message":  {Type: "string", Description: "公开消息正文，1到4000字"},
			"group_id": {Type: "string", Description: "可选，目标群的标识；与 user_id 互斥，省略目标为当前会话"},
			"user_id":  {Type: "string", Description: "可选，目标私聊用户的标识；与 group_id 互斥"},
		}, []string{"message"}, func(ctx context.Context, args map[string]interface{}) (string, error) {
			target, err := qqMessageTargetFor(core.EventFrom(ctx), args)
			if err != nil {
				return "", err
			}
			text, _ := args["message"].(string)
			return s.sendQQMessage(ctx, target, text)
		})
	t.Risk = RiskLow // Cross-conversation medium floor is enforced in executeTool.
	t.Timeout = 15 * time.Second
	return t
}

type qqOutputKey struct{}
type qqOutputState struct {
	mu   sync.Mutex
	sent map[qqMessageTarget]map[string]bool
}

func qqAlreadySent(ctx context.Context, ev *core.Event, text string) bool {
	state, _ := ctx.Value(qqOutputKey{}).(*qqOutputState)
	if state == nil {
		return false
	}
	target, err := qqMessageTargetFor(ev, nil)
	if err != nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.sent[target][cleanAssistantOutput(text)]
}

func (s *Service) sendQQMessage(ctx context.Context, target qqMessageTarget, text string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := s.checkRunGroupAI(ctx); err != nil {
		return "", err
	}
	text = cleanAssistantOutput(text)
	if n := len([]rune(text)); n == 0 || n > 4000 {
		return "", fmt.Errorf("消息正文须为1到4000字")
	}
	if target.groupID != "" && !s.groupAIEnabled(target.groupID) {
		return "", fmt.Errorf("目标群 AI 已关闭")
	}
	state, _ := ctx.Value(qqOutputKey{}).(*qqOutputState)
	if state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.sent[target][text] {
			return `{"success":true,"duplicate":true,"note":"本轮已发送，未重复发送"}`, nil
		}
	}
	segs := s.bot.MessageSegments(target.groupID, text)
	var id string
	var err error
	if sender, ok := s.bot.Sender.(core.ReceiptSender); ok {
		id, err = sender.SendMessageWithReceipt(ctx, target.groupID, target.userID, segs)
		if err == nil && id == "" {
			err = fmt.Errorf("没有取得有效消息回执")
		}
	} else if target.groupID != "" {
		err = s.bot.Sender.SendGroupMsg(target.groupID, "", segs)
	} else {
		err = s.bot.Sender.SendPrivateMsg(target.userID, segs)
	}
	if err != nil {
		return "", fmt.Errorf("QQ 发送失败，结果可能不确定，请勿自动重试: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("QQ 发送中断，结果可能已产生，请勿自动重试: %w", err)
	}
	if state != nil {
		if state.sent[target] == nil {
			state.sent[target] = map[string]bool{}
		}
		state.sent[target][text] = true
	}
	if target.groupID != "" {
		s.recordGroupMsg(target.groupID, "assistant", "", text)
	}
	// 刚发出一条可见消息后客户端会收起“对方正在输入...”，若任务仍在继续，立刻续发。
	pingTyping(ctx)
	result, _ := json.Marshal(map[string]interface{}{"success": true, "message_id": id})
	return string(result), nil
}

// Only public assistant content is delivered; reasoning fields and arguments are
// never read. Explicit current-chat sends take precedence to avoid double posts.
func (s *Service) publishToolProgress(ctx context.Context, msg *Message) {
	text := strings.TrimSpace(msg.TextContent())
	if text == "" {
		return
	}
	ev := core.EventFrom(ctx)
	for _, tc := range msg.ToolCalls {
		if !isQQOutputTool(tc.Function.Name) && tc.Function.Name != "send_multiple_messages" {
			continue
		}
		if tc.Function.Name == "send_multiple_messages" {
			return
		}
		var args map[string]interface{}
		if json.Unmarshal([]byte(tc.Function.Arguments), &args) == nil {
			if target, err := qqMessageTargetFor(ev, args); err == nil && target.isCurrent(ev) {
				return
			}
		}
	}
	target, err := qqMessageTargetFor(ev, nil)
	if err != nil {
		return
	}
	// 本轮启用了播报器时，公开正文也走同一个发送 worker：既不在模型循环里
	// 等网络，也与进度播报共用 sendMu，msg_seq 不会因并发而乱序。
	if tracker := progressFrom(ctx); tracker != nil && tracker.enqueueRaw(ctx, text) {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := s.sendQQMessage(sendCtx, target, text); err != nil {
		log.Printf("[ai] progress_delivery_failed")
	}
}
