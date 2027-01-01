package ai

import (
	"context"
	"strings"
	"testing"

	"gobot/core"
)

type mentionTestSender struct {
	*securitySender
	messages   [][]core.Segment
	messageErr error
}

func (s *mentionTestSender) SendMessageWithReceipt(ctx context.Context, gid, uid string, segs []core.Segment) (string, error) {
	s.messages = append(s.messages, segs)
	return "82", s.messageErr
}

func TestQQOutputConvertsMentionMarkers(t *testing.T) {
	s := groupPolicyFixture(t)
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	sender := &mentionTestSender{securitySender: s.bot.Sender.(*securitySender)}
	s.bot.SetSender(sender)
	ctx := core.WithEvent(context.Background(), securityEvent("3", "10", ""))
	ctx = context.WithValue(ctx, qqOutputKey{}, &qqOutputState{sent: map[qqMessageTarget]map[string]bool{}})
	result := s.executeTool(ctx, callFor("qq_send_message", `{"message":"你好 [@昵称(4)] [CQ:at,qq=all]"}`, "normal"))
	if !strings.Contains(result, `"success":true`) || len(sender.messages) != 1 || sender.messages[0][1].Type != "at" || sender.messages[0][1].Data["qq"] != "4" {
		t.Fatal(result, sender.messages)
	}
	// The same text in the same turn is delivered only once.
	result = s.executeTool(ctx, callFor("qq_send_message", `{"message":"你好 [@昵称(4)] [CQ:at,qq=all]"}`, "normal"))
	if !strings.Contains(result, `"duplicate":true`) || len(sender.messages) != 1 {
		t.Fatal("duplicate message sent twice", result)
	}
	off := false
	s.cfg.Features.AtSend = &off
	result = s.executeTool(ctx, callFor("qq_send_message", `{"message":"禁用转换 [@4]"}`, "off"))
	if len(sender.messages) != 2 || len(sender.messages[1]) != 1 || sender.messages[1][0].Type != "text" {
		t.Fatal("disabled mention conversion still applied", result, sender.messages)
	}
}

func TestMentionInputWithoutRawMessage(t *testing.T) {
	ev := &core.Event{DetailType: "group", UserID: "3", Message: []core.Segment{
		{Type: "at", Data: map[string]interface{}{"qq": "4", "name": "昵称"}},
		core.TextSegment(" 你好"),
	}}
	if got := eventUserContent(ev); got != "@昵称 你好" {
		t.Fatal(got)
	}
	ev.Message[0].Data = map[string]interface{}{"qq": "4"}
	if got := eventUserContent(ev); got != " 你好" {
		t.Fatal("mention without a known name should not leak identifiers", got)
	}
}
