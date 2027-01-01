package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

// 只保留入站相关日志，避免被其它适配层日志干扰。
func inboundLines(lines []string) []string {
	var out []string
	for _, line := range lines {
		if strings.Contains(line, "[adapter] inbound ") {
			out = append(out, line)
		}
	}
	return out
}

// B16 ②: 每条入站消息必须留下一行可判读的 INFO —— 事件类型、群/私聊、
// 是否 @ 到、是否交给上下文链路。没有这行，"到底收没收到全量群消息"
// 只能靠猜。同时正文绝对不能进日志。
func TestInboundMessageLogsShapeWithoutBody(t *testing.T) {
	bot, _ := newTestBot(t)
	logs := captureLog(t)

	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{
		"id":"LOG1","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},
		"content":"机密正文甲"}`)})
	bot.dispatch(wsFrame{T: eventGroupATMessage, D: json.RawMessage(`{
		"id":"LOG2","group_openid":"G10","author":{"id":"U3","member_openid":"M3"},
		"content":"机密正文乙","mentions":[{"id":"U9","member_openid":"BOT","is_you":true}]}`)})
	bot.dispatch(wsFrame{T: eventC2CMessage, D: json.RawMessage(`{
		"id":"LOG3","author":{"id":"U4"},"content":"机密正文丙"}`)})

	lines := inboundLines(logs())
	if len(lines) != 3 {
		t.Fatalf("三条入站应各留一行, got %d: %v", len(lines), lines)
	}
	for _, want := range []string{"event=GROUP_MESSAGE_CREATE", "detail=group", "msg=LOG1", "mentioned=false", "context=handed_to_ai"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("群消息日志缺少 %q: %s", want, lines[0])
		}
	}
	for _, want := range []string{"event=GROUP_AT_MESSAGE_CREATE", "detail=group", "msg=LOG2", "mentioned=true", "context=handed_to_ai"} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("@ 消息日志缺少 %q: %s", want, lines[1])
		}
	}
	for _, want := range []string{"event=C2C_MESSAGE_CREATE", "detail=private", "msg=LOG3", "mentioned=false"} {
		if !strings.Contains(lines[2], want) {
			t.Fatalf("私聊日志缺少 %q: %s", want, lines[2])
		}
	}
	for _, line := range lines {
		for _, body := range []string{"机密正文甲", "机密正文乙", "机密正文丙"} {
			if strings.Contains(line, body) {
				t.Fatalf("入站日志泄露了消息正文 %q: %s", body, line)
			}
		}
	}
}

// 被丢弃的入站也要有一行原因，否则只看到"少了一条"仍然无法判断。
func TestInboundDropLogsReasonWithoutBody(t *testing.T) {
	bot, _ := newTestBot(t)
	logs := captureLog(t)

	raw := `{"id":"DROP1","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"机密正文丁"}`
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(raw)})
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(raw)}) // 同 ID 重复推送
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"DROP2","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"   "}`)})
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"DROP3","group_openid":"G10","author":{"id":"U2","member_openid":"M2","bot":true},"content":"机密正文戊"}`)})

	lines := inboundLines(logs())
	all := strings.Join(lines, "\n")
	for _, want := range []string{
		"msg=DROP1 dropped=duplicate_id",
		"msg=DROP2 dropped=empty_content",
		"msg=DROP3 dropped=self_bot",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("缺少丢弃原因 %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "机密正文丁") || strings.Contains(all, "机密正文戊") {
		t.Fatalf("丢弃日志泄露正文:\n%s", all)
	}
}
