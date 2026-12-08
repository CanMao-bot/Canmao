package autonote

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Draft 是模型输出的结构。skip=true 表示这段对话不值得记录。
type Draft struct {
	Skip        bool     `json:"skip"`
	Reason      string   `json:"reason"`
	Title       string   `json:"title"`
	Slug        string   `json:"slug"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Project     string   `json:"project"`
	Importance  int      `json:"importance"`
	Body        string   `json:"body"`
	IndexLine   string   `json:"index_line"`
}

const distillSystemPrompt = `你是长期记忆蒸馏器。输出会被直接写进 markdown 笔记库，供以后检索。
只输出一个 JSON 对象，不要解释、不要代码块、不要多余文字。`

// distillUserPrompt 刻意把“不记什么”和“不写什么”写死在提示里：模型是第二道
// 闸门，第一道是 worthRecording 的确定性规则。
func distillUserPrompt(transcript string) string {
	return `请把下面这段对话蒸馏成一篇对未来有用的主题笔记。

要求：
1. 只保留以后还用得上的内容：结论、决定、方案、参数、踩坑与原因、待办。
   不要复述寒暄、重复确认、助手的长篇解释，也不要把对话原样抄一遍。
2. 如果整段对话没有新增事实（纯闲聊、表情、单字回复、重复内容、单纯问候），
   输出 {"skip":true,"reason":"简短原因"}。
3. 绝不写入任何凭据：token、secret、api key、密码、私钥、完整手机号。
   必须提到时只写“位置”（例如“配置项 clientSecret”），不要写值。
4. 正文用中文 markdown，小标题分段，不超过 1200 字。

输出字段（skip=false 时全部必填）：
{"skip":false,"title":"短标题(<=30字)","slug":"文件名(短横线或中文均可)","description":"一句话说明",
"tags":["标签"],"project":"主题分组","importance":1,"body":"markdown 正文","index_line":"给每日索引的一句话"}

[对话]
` + transcript
}

// parseDraft 解析模型输出。容忍 ```json 围栏与前后噪声，但字段缺失视为失败，
// 由调用方重试。
func parseDraft(raw string) (*Draft, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, fmt.Errorf("模型输出为空")
	}
	if strings.HasPrefix(text, "```") {
		if i := strings.Index(text, "\n"); i >= 0 {
			text = text[i+1:]
		}
		if i := strings.LastIndex(text, "```"); i >= 0 {
			text = text[:i]
		}
	}
	if i := strings.Index(text, "{"); i > 0 {
		text = text[i:]
	}
	if i := strings.LastIndex(text, "}"); i >= 0 && i < len(text)-1 {
		text = text[:i+1]
	}
	var d Draft
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &d); err != nil {
		return nil, fmt.Errorf("解析蒸馏 JSON: %w", err)
	}
	if d.Skip {
		if strings.TrimSpace(d.Reason) == "" {
			d.Reason = "model_skip"
		}
		return &d, nil
	}
	if strings.TrimSpace(d.Title) == "" {
		return nil, fmt.Errorf("蒸馏结果缺少 title")
	}
	if strings.TrimSpace(d.Body) == "" {
		return nil, fmt.Errorf("蒸馏结果缺少 body")
	}
	return &d, nil
}

var (
	// 刻意不用 \b：中文标签（“密码=…”）在 RE2 的 ASCII 词边界下匹配不到。
	// 宁可多隐藏一点，也不能漏。
	secretKVPattern   = regexp.MustCompile(`(?i)(client[_-]?secret|app[_-]?secret|secret|access[_-]?token|refresh[_-]?token|bot[_-]?token|token|api[_-]?key|apikey|password|passwd|pwd|密码|密钥|令牌)(\s*[:=：]\s*)("[^"\n]*"|'[^'\n]*'|[^\s,;，；]+)`)
	tokenPattern      = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})\b`)
	privateKeyPattern = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`)
	mobilePattern     = regexp.MustCompile(`(^|[^0-9])1[3-9][0-9]{9}([^0-9]|$)`)
	cqCodePattern     = regexp.MustCompile(`\[CQ:[^\]]*\]`)
	userTagPattern    = regexp.MustCompile(`\[用户[^\]]*\]`)
)

// redact 在“送进模型之前”和“写进文件之前”各执行一次：前者保证密钥不会离开
// 进程，后者是纵深防御（模型可能自行复述）。只保留“位置”，不留“值”。
func redact(text string) string {
	if text == "" {
		return ""
	}
	out := privateKeyPattern.ReplaceAllString(text, "[已隐藏私钥]")
	out = secretKVPattern.ReplaceAllString(out, "${1}${2}<已隐藏>")
	out = tokenPattern.ReplaceAllString(out, "<已隐藏>")
	out = mobilePattern.ReplaceAllString(out, "${1}1**********${2}")
	return out
}

// 阈值：整段待处理对话里用户侧的“有效字符”与不同词项都太少时视为闲聊。
const (
	minInformativeRunes = 12
	minUniqueTerms      = 4
)

// worthRecording 是“值不值得记”的确定性判据（模型 skip 是第二道闸门）。
// 只看用户发言：助手回复天然很长，用它判断会让任何一段闲聊都“看起来有内容”。
func worthRecording(msgs []Message) (bool, string) {
	userMsgs := 0
	runes := 0
	var text strings.Builder
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		clean := stripDecorations(m.Content)
		if clean == "" {
			continue
		}
		userMsgs++
		runes += len([]rune(clean))
		text.WriteString(clean)
		text.WriteString("\n")
	}
	if userMsgs == 0 {
		return false, "no_user_messages"
	}
	if runes < minInformativeRunes {
		return false, "too_short"
	}
	if ackOnly(text.String()) {
		return false, "chit_chat"
	}
	if len(uniqueTerms(text.String())) < minUniqueTerms {
		return false, "no_new_facts"
	}
	return true, ""
}

// stripDecorations 去掉 CQ 码、合并会话的发送者标记、表情、空白与标点，
// 只留“信息字符”。
func stripDecorations(s string) string {
	s = cqCodePattern.ReplaceAllString(s, " ")
	s = userTagPattern.ReplaceAllString(s, " ")
	var b strings.Builder
	for _, r := range s {
		if isEmoji(r) || unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isEmoji(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0xFE00 && r <= 0xFE0F:
		return true
	case r == 0x200D:
		return true
	}
	return false
}

var ackPhrases = map[string]bool{
	"好": true, "好的": true, "好滴": true, "行": true, "可以": true, "对": true,
	"是": true, "嗯": true, "嗯嗯": true, "哦": true, "噢": true, "收到": true,
	"谢谢": true, "谢": true, "谢啦": true, "在吗": true, "你好": true, "嗨": true,
	"哈": true, "哈哈": true, "哈哈哈": true, "笑死": true, "草": true,
	"ok": true, "okay": true, "yes": true, "no": true, "hi": true, "hello": true,
}

func ackOnly(text string) bool {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	seen := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		seen = true
		if !ackPhrases[strings.ToLower(line)] {
			return false
		}
	}
	return seen
}

// uniqueTerms 用拉丁词 + 中文二元组估计“有没有新东西”，不引入分词依赖。
func uniqueTerms(text string) map[string]bool {
	terms := map[string]bool{}
	var word []rune
	var prev rune
	flush := func() {
		if len(word) >= 2 {
			terms[strings.ToLower(string(word))] = true
		}
		word = nil
	}
	for _, r := range text {
		if r < 128 {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
				word = append(word, r)
			} else {
				flush()
			}
			prev = 0
			continue
		}
		flush()
		if unicode.Is(unicode.Han, r) {
			if prev != 0 {
				terms[string([]rune{prev, r})] = true
			}
			prev = r
		} else {
			prev = 0
		}
	}
	flush()
	return terms
}

// capMessages 从最新往回取，保证“最近的上下文”优先留下；超限截断并返回
// truncated=true 供调用方记日志。
func capMessages(msgs []Message, maxCount, maxRunes int) ([]Message, bool) {
	truncated := false
	if len(msgs) > maxCount {
		msgs = msgs[len(msgs)-maxCount:]
		truncated = true
	}
	total := 0
	start := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		n := len([]rune(msgs[i].Content)) + 8
		// 至少保留最新一条：单条超长消息也不能让输入变成空。
		if total+n > maxRunes && start < len(msgs) {
			truncated = true
			break
		}
		total += n
		start = i
	}
	return append([]Message(nil), msgs[start:]...), truncated
}

// renderTranscript 生成送给模型的对话文本。system 消息（模式切换等）不参与；
// 每条消息单独截断，避免一条超长回复吃掉整个预算。
func renderTranscript(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		role := ""
		switch m.Role {
		case "user":
			role = "用户"
		case "assistant":
			role = "助手"
		default:
			continue
		}
		content := strings.TrimSpace(redact(m.Content))
		if content == "" {
			continue
		}
		content = clampRunes(content, 1200)
		b.WriteString(role)
		b.WriteString(": ")
		b.WriteString(content)
		b.WriteString("\n")
	}
	return b.String()
}
