package ai

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"gobot/core"
)

// 这四个正则就是验收要求里的“机器拦得住”:
// 下划线工具名 / 状态串 / 自指空转 / 退出码。
var bannedBroadcastPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`),
	regexp.MustCompile(`(?i)\b(succeeded|failed|pending|running|rejected|cancelled|canceled|ok)\b`),
	regexp.MustCompile(`消息已发送|正在发送|发送成功|已回复|回复成功|操作成功|发送失败`),
	regexp.MustCompile(`(?i)(exit\s*(status|code)|退出码|错误码)\s*[:=]?\s*\d+`),
}

func assertNoBannedBroadcast(t *testing.T, where, text string) {
	t.Helper()
	for _, re := range bannedBroadcastPatterns {
		if loc := re.FindString(text); loc != "" {
			t.Fatalf("%s 命中黑名单 %q: %q", where, loc, text)
		}
	}
}

// 实录原文: 用户看到的消息正文就是这一段。修复后它必须整条不发送。
func TestFinalReplySuppressesRecordedToolTrace(t *testing.T) {
	svc, recorder, _ := reportFixture(t)
	ev := securityEvent("3", "", "执行一下")
	ctx := core.WithEvent(context.Background(), ev)
	leak := "[本轮工具执行记录]\nqq_send_message [succeeded]: 消息已发送到当前会话。"

	if sent := svc.deliverFinalReply(ctx, ev, leak); sent != "" {
		t.Fatalf("工具执行记录被当成正文发送了: %q", sent)
	}
	texts, _ := recorder.snapshot()
	if len(texts) != 0 {
		t.Fatalf("用户不应收到任何消息, got %d: %+v", len(texts), texts)
	}
}

// 混合正文: 日志行删掉, 人话保留, 且发送内容仍然过黑名单。
func TestFinalReplyKeepsHumanTextWhenTraceMixedIn(t *testing.T) {
	svc, recorder, _ := reportFixture(t)
	ev := securityEvent("3", "", "执行一下")
	ctx := core.WithEvent(context.Background(), ev)
	reply := "[本轮工具执行记录]\nqq_send_message [succeeded]: 消息已发送到当前会话。\n结论：文件已生成。"

	sent := svc.deliverFinalReply(ctx, ev, reply)
	if !strings.Contains(sent, "结论：文件已生成。") {
		t.Fatalf("人话部分被误删: %q", sent)
	}
	assertNoBannedBroadcast(t, "最终回复", sent)
	texts, _ := recorder.snapshot()
	if len(texts) != 1 {
		t.Fatalf("应只发送一条清洗后的消息, got %d: %+v", len(texts), texts)
	}
}

// 直接锁住清洗函数本身, 不依赖上层调用链。
func TestStripToolLogLines(t *testing.T) {
	in := "[本轮工具执行记录]\nqq_send_message [succeeded]: 消息已发送到当前会话。\n\nget_chat_history [failed]: timeout"
	if got := stripToolLogLines(in); got != "" {
		t.Fatalf("纯工具日志应清洗为空, got %q", got)
	}
	mixed := "先说明结论。\n\n[本轮工具执行记录]\nrun_command [succeeded]: ok\n\n后面还有人话。"
	got := stripToolLogLines(mixed)
	if !strings.Contains(got, "先说明结论。") || !strings.Contains(got, "后面还有人话。") {
		t.Fatalf("清洗误删人话: %q", got)
	}
	assertNoBannedBroadcast(t, "清洗结果", got)
}
