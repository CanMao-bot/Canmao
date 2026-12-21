package adapter

import (
	"context"
	"strings"
	"testing"

	"gobot/core"
)

func TestPlainTextStripsMarkdown(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string // 必须出现
		deny []string // 必须不出现
	}{
		{
			name: "粗体与斜体",
			in:   "这是 **粗体**、__也是粗体__、*斜体* 和 _斜体_。",
			want: []string{"这是 粗体、也是粗体、斜体 和 斜体。"},
			deny: []string{"**", "__", "*斜", "_斜"},
		},
		{
			name: "行内代码",
			in:   "运行 `go test` 就行。",
			want: []string{"运行 go test 就行。"},
			deny: []string{"`"},
		},
		{
			name: "代码围栏整体降级",
			in:   "示例:\n```go\nfmt.Println(1)\n```\n结束",
			want: []string{"示例:\nfmt.Println(1)\n结束"},
			deny: []string{"```", "go\n"},
		},
		{
			name: "列表转圆点",
			in:   "- 第一项\n- 第二项\n  * 子项",
			want: []string{"· 第一项", "· 第二项", "  · 子项"},
			deny: []string{"- 第一项"},
		},
		{
			name: "标题保留文字",
			in:   "# 标题\n## 二级标题\n正文",
			want: []string{"标题", "二级标题", "正文"},
			deny: []string{"# "},
		},
		{
			name: "链接保留文字与地址",
			in:   "见 [文档](https://example.com/a)。",
			want: []string{"文档 (https://example.com/a)"},
			deny: []string{"]("},
		},
		{
			name: "表格逐行字段值",
			in:   "| 名字 | 年龄 |\n| --- | --- |\n| 小明 | 18 |\n| 小红 | 17 |",
			want: []string{"名字: 小明", "年龄: 18", "名字: 小红", "年龄: 17"},
			deny: []string{"|", "---"},
		},
		{
			name: "删除线去掉波浪号",
			in:   "这是 ~~旧方案~~，改用新方案。",
			want: []string{"这是 旧方案，改用新方案。"},
			deny: []string{"~~"},
		},
		{
			name: "普通数学不被当成斜体",
			in:   "2 * 3 * 4 = 24",
			want: []string{"2 * 3 * 4 = 24"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := plainText(tc.in)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("plainText(%q) = %q, 缺少 %q", tc.in, got, want)
				}
			}
			for _, deny := range tc.deny {
				if strings.Contains(got, deny) {
					t.Fatalf("plainText(%q) = %q, 仍残留 %q", tc.in, got, deny)
				}
			}
		})
	}
}

func TestHasMarkdownSyntax(t *testing.T) {
	markdown := []string{
		"**粗体**", "- 列表", "# 标题", "| a | b |", "[链接](https://x)", "```\ncode\n```", "用 `code`",
		"1. 有序列表", "> 引用块", "~~删除线~~", "---", "*斜体*", "_斜体_", "<https://x>",
	}
	for _, text := range markdown {
		if !hasMarkdownSyntax(text) {
			t.Fatalf("未识别 markdown: %q", text)
		}
	}
	for _, text := range []string{"你好，今天怎么样？", "2 * 3 * 4 = 24", "读作 a-b"} {
		if hasMarkdownSyntax(text) {
			t.Fatalf("误判为 markdown: %q", text)
		}
	}
}

func TestMarkdownUsedForStructuredReply(t *testing.T) {
	bot, platform := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("**粗体** 和 `code`")}); err != nil {
		t.Fatal(err)
	}
	requests := platform.sendRequests()
	if len(requests) != 1 {
		t.Fatalf("期望 1 次发送, got %d: %+v", len(requests), requests)
	}
	if intValue(requests[0]["msg_type"]) != 2 {
		t.Fatalf("结构化正文未使用 msg_type=2: %+v", requests[0])
	}
	markdown, ok := requests[0]["markdown"].(map[string]interface{})
	if !ok || markdown["content"] != "**粗体** 和 `code`" {
		t.Fatalf("markdown 请求体不正确: %+v", requests[0])
	}
	if _, exists := requests[0]["content"]; exists {
		t.Fatalf("markdown 与 content 必须互斥: %+v", requests[0])
	}
	if requests[0]["msg_id"] != "MSG_A" || intValue(requests[0]["msg_seq"]) != 1 {
		t.Fatalf("markdown 请求的锚点/序号错误: %+v", requests[0])
	}
}

func TestMarkdownUsedForTableAndCodeBlock(t *testing.T) {
	bot, platform := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	table := "| 名称 | 状态 |\n| --- | --- |\n| 构建 | 通过 |"
	code := "```go\nfmt.Println(1)\n```"
	for _, text := range []string{table, code} {
		if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment(text)}); err != nil {
			t.Fatal(err)
		}
	}
	requests := platform.sendRequests()
	if len(requests) != 2 {
		t.Fatalf("期望 2 次发送, got %d: %+v", len(requests), requests)
	}
	for i, text := range []string{table, code} {
		if intValue(requests[i]["msg_type"]) != 2 {
			t.Fatalf("第 %d 条结构化正文未使用 msg_type=2: %+v", i+1, requests[i])
		}
		markdown, ok := requests[i]["markdown"].(map[string]interface{})
		if !ok || markdown["content"] != text {
			t.Fatalf("第 %d 条 markdown 请求体不正确: %+v", i+1, requests[i])
		}
	}
}

func TestMarkdownPermissionDeniedFallsBackToPlainText(t *testing.T) {
	bot, platform := newTestBot(t)
	platform.markdownErrcode = codeNoMarkdownTemplate
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	text := "**结论**：先跑测试。\n- 第一步\n- 第二步"
	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment(text)}); err != nil {
		t.Fatal(err)
	}
	requests := platform.sendRequests()
	if len(requests) != 2 {
		t.Fatalf("期望 markdown 失败后只重发一次纯文本, got %d: %+v", len(requests), requests)
	}
	first, second := requests[0], requests[1]
	if intValue(first["msg_type"]) != 2 || intValue(second["msg_type"]) != 0 {
		t.Fatalf("降级链顺序错误: first=%+v second=%+v", first, second)
	}
	if first["msg_id"] != "MSG_A" || second["msg_id"] != "MSG_A" {
		t.Fatalf("降级重发必须沿用同一 msg_id: first=%+v second=%+v", first, second)
	}
	if intValue(first["msg_seq"]) != 1 || intValue(second["msg_seq"]) != 2 {
		t.Fatalf("降级重发的 msg_seq 必须递增(seq 回退会被 40054005 拒): first=%+v second=%+v", first, second)
	}
	content, _ := second["content"].(string)
	for _, want := range []string{"结论：先跑测试。", "· 第一步", "· 第二步"} {
		if !strings.Contains(content, want) {
			t.Fatalf("降级正文 = %q, 缺少 %q", content, want)
		}
	}
	for _, deny := range []string{"**", "- 第一步"} {
		if strings.Contains(content, deny) {
			t.Fatalf("降级正文仍残留 markdown 符号 %q: %q", deny, content)
		}
	}
	if _, exists := second["markdown"]; exists {
		t.Fatalf("降级请求不应再带 markdown: %+v", second)
	}
}

// 平台拒绝一次后, 本进程后续消息不再逐条尝试 markdown; 这不是“静默降级”:
// disableMarkdown 会打一条 WARN 日志说明原因。
func TestMarkdownPermissionDeniedIsRemembered(t *testing.T) {
	bot, platform := newTestBot(t)
	platform.markdownErrcode = codeNoMarkdownTemplate
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("**第一**")}); err != nil {
		t.Fatal(err)
	}
	if bot.markdownUsable() {
		t.Fatal("markdown 被拒后仍视为可用")
	}
	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("**第二**")}); err != nil {
		t.Fatal(err)
	}
	requests := platform.sendRequests()
	if len(requests) != 3 {
		t.Fatalf("第二次发送不应再尝试 markdown, got %d 次请求: %+v", len(requests), requests)
	}
	if intValue(requests[2]["msg_type"]) != 0 {
		t.Fatalf("第二次发送应为纯文本: %+v", requests[2])
	}
	if intValue(requests[2]["msg_seq"]) != 3 {
		t.Fatalf("同一 msg_id 的 seq 必须继续递增: %+v", requests[2])
	}
}

func TestPlainReplyStaysMsgTypeZero(t *testing.T) {
	bot, platform := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("你好，今天怎么样？")}); err != nil {
		t.Fatal(err)
	}
	requests := platform.sendRequests()
	if len(requests) != 1 || intValue(requests[0]["msg_type"]) != 0 {
		t.Fatalf("普通文本不应走 markdown: %+v", requests)
	}
	if requests[0]["content"] != "你好，今天怎么样？" {
		t.Fatalf("普通文本被改写: %+v", requests[0])
	}
}

// markdown 失败时, 最后一次重发仍必须是纯文本, 不能把原 markdown 塞进
// content 再发一次(那等于把裸符号直接发给用户)。
func TestMarkdownFallbackAfterReferenceRetryStaysPlain(t *testing.T) {
	bot, platform := newTestBot(t)
	platform.markdownErrcode = codeInvalidRequest
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{
		core.ReplySegment("REF_MISSING"),
		core.TextSegment("**要点**"),
	}); err != nil {
		t.Fatal(err)
	}
	requests := platform.sendRequests()
	if len(requests) < 2 {
		t.Fatalf("期望至少发生一次降级重发: %+v", requests)
	}
	final := requests[len(requests)-1]
	if intValue(final["msg_type"]) != 0 {
		t.Fatalf("最终重发应为纯文本: %+v", final)
	}
	if content, _ := final["content"].(string); strings.Contains(content, "**") {
		t.Fatalf("最终重发残留 markdown 符号: %q", content)
	}
}
