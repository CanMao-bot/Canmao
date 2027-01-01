package ai

import (
	"log"
	"strings"
)

// ai.system_prompt 的语义: 只承载“身份与语气覆盖”(名字、称呼、说话风格)。
// 工作方式、工具、审批、输出格式、安全规则不在这里重复书写——它们分别属于
// prompts/work.md、prompts/code.md 和 runtimeSystemPrompt 生成的安全段。
//
// 但历史部署里这个字段常常被写成一大段规则。这里不静默丢弃: 命中规则特征的行
// 会被忽略, 并在启动时用 WARN 列出被忽略的内容, 让用户把规则搬到正确的位置。
var systemPromptRuleMarkers = []string{
	"ask_user",
	"工具",
	"审批",
	"审核",
	"权限",
	"绕过",
	"工作方式",
	"Markdown",
	"markdown",
	"纯文本",
	"不要长篇",
	"不虚构",
	"一次性提出",
	"调用",
	"步骤",
}

// narrowSystemPrompt 把 ai.system_prompt 收窄为身份与语气描述。
// 返回保留的文本与被忽略的规则行(供 WARN 使用)。
func narrowSystemPrompt(raw string) (string, []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	var kept []string
	var dropped []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && systemPromptLineIsRule(trimmed) {
			dropped = append(dropped, trimmed)
			continue
		}
		kept = append(kept, line)
	}
	if len(dropped) == 0 {
		return raw, nil
	}
	return collapsePromptBlanks(strings.Join(kept, "\n")), dropped
}

func systemPromptLineIsRule(line string) bool {
	for _, marker := range systemPromptRuleMarkers {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

func collapsePromptBlanks(text string) string {
	var out []string
	blank := false
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			if blank {
				continue
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// promptOverride 返回收窄后的 ai.system_prompt。第一次调用时做迁移检查:
// 规则行被忽略要打 WARN; 与 persona 同时存在也要提醒“覆盖”关系。
func (s *Service) promptOverride() string {
	s.promptOnce.Do(func() {
		kept, dropped := narrowSystemPrompt(s.cfg.AI.SystemPrompt)
		s.promptBase = kept
		if len(dropped) > 0 {
			preview := strings.Join(dropped, " | ")
			if r := []rune(preview); len(r) > 300 {
				preview = string(r[:300]) + "…"
			}
			log.Printf("[prompt] WARN ai.system_prompt 语义已收窄为“身份与语气覆盖”，以下 %d 行规则不再生效；请把工作方式移到 prompts/work.md、prompts/code.md，权限与安全交给运行时安全段: %s", len(dropped), preview)
		}
		if kept != "" && s.cfg.Persona.Enabled {
			log.Printf("[prompt] WARN ai.system_prompt 非空且 persona 已启用：该字段会覆盖 persona 的身份与语气；只想用 persona 时请删除此字段。")
		}
	})
	return s.promptBase
}