package adapter

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gobot/core"
)

// captureLog 捕获适配层日志; 测试结束恢复, 避免影响其它用例。
func captureLog(t *testing.T) func() []string {
	t.Helper()
	old := logPrintf
	var mu sync.Mutex
	var lines []string
	logPrintf = func(format string, args ...interface{}) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { logPrintf = old })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func shapeLogs(lines []string) []string {
	var out []string
	for _, line := range lines {
		if strings.Contains(line, "send_shape") {
			out = append(out, line)
		}
	}
	return out
}

// 发送形态只在首次发送或状态变化时记录: 实际 msg_type、markdown、降级、
// markdownOff 记忆状态都能从日志看出来, 但相同形态不会每条刷屏。
func TestSendShapeLoggedOnceAndOnStateChange(t *testing.T) {
	logs := captureLog(t)
	bot, _ := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	send := func(text string) {
		t.Helper()
		if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment(text)}); err != nil {
			t.Fatal(err)
		}
	}
	send("**粗体**")
	send("**再一条粗体**")
	got := shapeLogs(logs())
	if len(got) != 1 || !strings.Contains(got[0], "msg_type=2 markdown=true") || !strings.Contains(got[0], "downgraded=false") {
		t.Fatalf("首条 markdown 应只记录一次实际形态: %v", got)
	}
	send("普通文本")
	got = shapeLogs(logs())
	if len(got) != 2 || !strings.Contains(got[1], "msg_type=0 markdown=false") || !strings.Contains(got[1], "downgraded=false") {
		t.Fatalf("形态从 markdown 变纯文本应记录一次: %v", got)
	}
}

func TestDescribeSendShapeReportsMarkdownAndButtons(t *testing.T) {
	bot, _ := newTestBot(t)
	shape := bot.DescribeSendShape()
	if !shape.MarkdownUsable || shape.MarkdownOff || shape.ButtonsRenderable {
		t.Fatalf("初始发送形态错误: %+v", shape)
	}
	if !strings.Contains(shape.ButtonsNote, "§11") {
		t.Fatalf("按钮结论必须引用真机实测: %+v", shape)
	}
	bot.disableMarkdown(codeNoMarkdownTemplate)
	shape = bot.DescribeSendShape()
	if shape.MarkdownUsable || !shape.MarkdownOff || shape.MarkdownOffCode != codeNoMarkdownTemplate {
		t.Fatalf("降级后的发送形态错误: %+v", shape)
	}
}

func TestSendShapeLogsMarkdownDowngradeOnce(t *testing.T) {
	logs := captureLog(t)
	bot, platform := newTestBot(t)
	platform.markdownErrcode = codeNoMarkdownTemplate
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	send := func() {
		t.Helper()
		if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("**第一**")}); err != nil {
			t.Fatal(err)
		}
	}
	send()
	send()
	got := shapeLogs(logs())
	if len(got) != 1 {
		t.Fatalf("降级形态应只记录一次, got %v", got)
	}
	for _, want := range []string{
		"msg_type=0", "markdown=false", "downgraded=true", "markdownOff=true", "markdownOffCode=40034127",
	} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("降级日志缺少 %q: %s", want, got[0])
		}
	}
}
