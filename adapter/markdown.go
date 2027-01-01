package adapter

import (
	"regexp"
	"strings"

	"gobot/core"
)

// markdownRejected 判断平台错误码是否表示“这条消息不能按 markdown 发”。
// 40034127 实测出现在缺少 markdown 模板权限的场景; 40034105 是群主动消息拒绝,
// 40011000 是结构/参数异常。三者都不代表网络失败, 请求已被平台解析并拒绝,
// 所以用同一内容换成纯文本重发是安全的(不会产生第二条可见消息)。
func markdownRejected(code int) bool {
	switch code {
	case codeNoMarkdownTemplate, codeGroupActiveImage, codeInvalidRequest:
		return true
	default:
		return false
	}
}

type markdownRule struct {
	re   *regexp.Regexp
	repl string
}

// markdownSyntax 用来判断一段正文是否真的带 markdown 结构。
// 只有“看起来像 markdown”的正文才走 msg_type=2: 普通中文句子继续走 msg_type=0,
// 这样即使 app 没有 markdown 权限, 也不会为每条闲聊都触发一次失败请求。
var markdownSyntax = regexp.MustCompile(
	"(?s)```|" + // 代码围栏
		`\*\*[^*\n]+\*\*|` + // 粗体
		`__[^_\n]+__|` + // 粗体(下划线)
		`~~[^~\n]+~~|` + // 删除线
		`(?:^|[^*\p{L}\p{N}])\*[^*\s][^*\n]*?\*(?:[^*\p{L}\p{N}]|$)|` + // 斜体(*...*)
		`(?:^|[^\p{L}\p{N}_])_[^_\s][^_\n]*?_(?:[^\p{L}\p{N}_]|$)|` + // 斜体(_..._)
		"`[^`\n]+`|" + // 行内代码
		`(?m)^#{1,6}\s|` + // 标题
		`(?m)^\s*[-*+]\s|` + // 无序列表
		`(?m)^\s*\d+[.)]\s|` + // 有序列表
		`(?m)^\s*>\s?|` + // 引用块
		`(?m)^\s*(?:-{3,}|\*{3,}|_{3,})\s*$|` + // 水平分割线
		`(?m)^\s*\|.*\|\s*$|` + // 表格
		`\[[^\]\n]+\]\([^)\s]+\)|` + // 链接/图片
		`<https?://[^>\s]+>`, // 尖括号链接
)

// hasMarkdownSyntax 报告正文是否包含需要渲染的 markdown 结构。
func hasMarkdownSyntax(text string) bool {
	return markdownSyntax.MatchString(text)
}

var (
	reImage       = regexp.MustCompile(`!\[([^\]\n]*)\]\(([^)\s]+)\)`)
	reLink        = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
	reFence       = regexp.MustCompile("(?ms)^```[^\\n]*\\n(.*?)\\n^```[ \\t]*\\n?")
	reFenceOpen   = regexp.MustCompile("(?m)^```[^\\n]*\\n?")
	reFenceClose  = regexp.MustCompile("(?m)^```[ \\t]*$")
	reInlineCode  = regexp.MustCompile("`([^`\\n]+)`")
	reBoldStar    = regexp.MustCompile(`\*\*([^*\n]+?)\*\*`)
	reBoldUnder   = regexp.MustCompile(`__([^_\n]+?)__`)
	reStrike      = regexp.MustCompile(`~~([^~\n]+?)~~`)
	reItalicStar  = regexp.MustCompile(`\*(\S(?:[^*\n]*?[^\s*])?)\*`)
	reItalicUnder = regexp.MustCompile(`(^|[^\p{L}\p{N}_])_(\S(?:[^_\n]*?[^\s_])?)_([^\p{L}\p{N}_]|$)`)
	reHeading     = regexp.MustCompile(`(?m)^#{1,6}[ \t]*`)
	reQuote       = regexp.MustCompile(`(?m)^[ \t]*>[ \t]?`)
	reBullet      = regexp.MustCompile(`(?m)^([ \t]*)[-*+][ \t]+`)
	reHairline    = regexp.MustCompile(`(?m)^[ \t]*(?:-{3,}|\*{3,}|_{3,})[ \t]*$`)
	reTableSep    = regexp.MustCompile(`^[ \t]*\|?[ \t]*:?-{1,}:?[ \t]*(?:\|[ \t]*:?-{1,}:?[ \t]*)+\|?[ \t]*$`)
	reManyBlanks  = regexp.MustCompile(`\n{3,}`)
)

// PlainText 把 markdown 降级成适合 QQ 纯文本消息的内容。降级必须“完整”:
// 宁可多去掉一个符号, 也不能把裸 ** 或 | 留在群里。
func PlainText(markdown string) string { return plainText(markdown) }

func plainText(markdown string) string {
	text := strings.ReplaceAll(markdown, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return markdown
	}

	// 图片变成“图片: alt (url)”; 必须在链接之前处理, 否则会残留一个 "!"。
	text = reImage.ReplaceAllString(text, "图片: $1 ($2)")
	// 代码围栏整体降级: 去掉围栏与语言标识, 保留代码正文。
	text = reFence.ReplaceAllString(text, "$1\n")
	text = reFenceOpen.ReplaceAllString(text, "")
	text = reFenceClose.ReplaceAllString(text, "")
	// 行内代码: 去掉反引号, 保留内容。
	text = reInlineCode.ReplaceAllString(text, "$1")
	// 表格逐行降级为“字段: 值”。
	text = plainTables(text)
	// 标题、引用、分隔线、列表符号。
	text = reHeading.ReplaceAllString(text, "")
	text = reQuote.ReplaceAllString(text, "")
	text = reHairline.ReplaceAllString(text, "")
	text = reBullet.ReplaceAllString(text, "$1· ")
	// 链接: [文字](url) -> 文字 (url)。
	text = reLink.ReplaceAllString(text, "$1 ($2)")
	// 强调符号; 顺序必须是粗体先于斜体。
	text = reBoldStar.ReplaceAllString(text, "$1")
	text = reBoldUnder.ReplaceAllString(text, "$1")
	text = reStrike.ReplaceAllString(text, "$1")
	text = reItalicStar.ReplaceAllString(text, "$1")
	text = reItalicUnder.ReplaceAllString(text, "$1$2$3")

	text = reManyBlanks.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

// plainTables 把连续的 markdown 表格行转换成“· 表头: 单元格；…”。
// 没有分隔行(| --- |)的普通竖线文本不算表格, 原样保留。
func plainTables(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if !strings.Contains(line, "|") || i+1 >= len(lines) || !reTableSep.MatchString(lines[i+1]) {
			out = append(out, line)
			continue
		}
		header := splitTableRow(line)
		i++ // 跳过分隔行
		for i+1 < len(lines) && strings.Contains(lines[i+1], "|") && strings.TrimSpace(lines[i+1]) != "" {
			i++
			cells := splitTableRow(lines[i])
			if len(cells) == 0 || (len(cells) == 1 && cells[0] == "") {
				continue
			}
			parts := make([]string, 0, len(cells))
			for j, cell := range cells {
				if strings.TrimSpace(cell) == "" {
					continue
				}
				if j < len(header) && strings.TrimSpace(header[j]) != "" {
					parts = append(parts, header[j]+": "+cell)
				} else {
					parts = append(parts, cell)
				}
			}
			if len(parts) > 0 {
				out = append(out, "· "+strings.Join(parts, "；"))
			}
		}
	}
	return strings.Join(out, "\n")
}

func splitTableRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

// ---- markdown 能力状态 ----

// markdownUsable 报告本进程是否还可以尝试 markdown。平台权限在进程生命周期内
// 不会变化, 所以一旦被拒就记住结果, 后续消息直接走纯文本, 不再每条都失败一次。
func (c *QQBot) markdownUsable() bool {
	c.markdownMu.Lock()
	defer c.markdownMu.Unlock()
	return !c.markdownOff
}

func (c *QQBot) disableMarkdown(code int) {
	c.markdownMu.Lock()
	already := c.markdownOff
	c.markdownOff = true
	c.markdownOffCode = code
	c.markdownMu.Unlock()
	if !already {
		logPrintf("[adapter] markdown 渲染不可用(code=%d), 本进程后续消息改用纯文本; 如已申请模板权限请重启", code)
	}
}

// markdownState 返回当前进程的 markdown 记忆状态。
func (c *QQBot) markdownState() (off bool, code int) {
	c.markdownMu.Lock()
	defer c.markdownMu.Unlock()
	return c.markdownOff, c.markdownOffCode
}

// DescribeSendShape 报告发送形态事实。按钮状态不是“接口存在所以可用”:
// 真机实测 keyboard 报文返回 200, 但客户端完全不渲染(docs/qq-realdevice-probe.md §11),
// 所以这里明确报告不可渲染, 避免模型把 HTTP 200 当成功能可用。
func (c *QQBot) DescribeSendShape() core.SendShape {
	off, code := c.markdownState()
	return core.SendShape{
		MarkdownUsable:    !off,
		MarkdownOff:       off,
		MarkdownOffCode:   code,
		ButtonsRenderable: false,
		ButtonsNote:       "keyboard 报文平台返回 200，但客户端不渲染（docs/qq-realdevice-probe.md §11）",
	}
}

// logSendShape 记录实际发送形态。key 描述持续状态(msg_type/markdown/
// markdownOff), force 用于“本次发生了降级”这种一次性事件: 降级必须留痕,
// 但降级后的后续纯文本不再重复刷屏。
func (c *QQBot) logSendShape(key, detail string, force bool) {
	c.shapeMu.Lock()
	if !force && key == c.shapeLast {
		c.shapeMu.Unlock()
		return
	}
	c.shapeLast = key
	c.shapeMu.Unlock()
	logPrintf("[adapter] send_shape %s", detail)
}

// textPayload 组装一条文本消息。markdown 与 content 互斥:
// msg_type=2 只带 markdown 对象, 纯文本只带 content。
func textPayload(markdown bool, text, reference string) map[string]interface{} {
	payload := map[string]interface{}{}
	if markdown {
		payload["msg_type"] = 2
		payload["markdown"] = map[string]interface{}{"content": text}
	} else {
		payload["msg_type"] = 0
		payload["content"] = text
	}
	if reference != "" {
		payload["message_reference"] = map[string]interface{}{
			"message_id": reference, "ignore_get_message_error": true,
		}
	}
	return payload
}
