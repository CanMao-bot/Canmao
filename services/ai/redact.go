package ai

import (
	"fmt"
	"regexp"
	"strings"
)

// B22 ①：凭据清洗。
//
// B10 的脱敏只覆盖"日志输出"（tool_log.go 只输出固定分类标签）。真机事故 A 证明
// 那样不够：工具结果会进两处持久化/可复原的位置——
//
//	① 拼进 messages 交给模型（模型能看到，就可能在回复/后续上下文里复述）；
//	② agent_steps.args / result 落进 session.db（可被任何读库的人看到）。
//
// 所以清洗必须在这两条边界上各过一遍，而不是只在日志里做。这里只做"形状替换"：
// 命中即替换成 <REDACTED:形状:原长度>，保留"这里原本有个 115 字节的 sk 密钥"
// 这类可诊断信息，但不保留任何原文片段。
const redactedTagPrefix = "<REDACTED:"

var (
	// PEM 私钥块：整段吞掉。先于其它规则执行，避免块内换行把 value 规则切断。
	rePEMPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	// JWT 三段式：header.payload.signature，header 恒以 eyJ 开头。
	reJWT = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`)
	// Authorization: Bearer <token>
	reBearer = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]{12,}=*`)
	// sk-* / sk-sp-* 一类模型密钥。\b 保证 "task-"、"risk-"、"skill" 不被误伤：
	// 这些词里 sk 前面是字母（词内），没有词边界。
	reSKKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`)
	// QQ 文件下载 rkey，长且可直接取文件。
	reRKey = regexp.MustCompile(`(?i)\brkey=[^\s&"'<>]{8,}`)
	// key=value / key: value 形态。值要求 ≥16 字符且不含空白/引号/分隔符，
	// 这样 "password: required" 这类说明文字不会被误伤（真机密钥 41/115 位）。
	reKeyValue = regexp.MustCompile(`(?i)\b(secret|api[_-]?key|access[_-]?key|secret[_-]?key|client[_-]?secret|password|passwd|token)\b\s*[:=]\s*["']?([^\s"',;<>]{16,})["']?`)
)

func redactedTag(shape string, size int) string {
	return fmt.Sprintf("%s%s:%d>", redactedTagPrefix, shape, size)
}

// redactSensitive 是唯一的清洗实现。幂等：替换后的标签不会再命中任何规则
// （标签里没有 "sk-"、没有 "key=value"，长度数字也不足 16 位）。
func redactSensitive(text string) string {
	if text == "" {
		return text
	}
	out := text
	out = rePEMPrivateKey.ReplaceAllStringFunc(out, func(m string) string {
		return redactedTag("pem", len(m))
	})
	out = reJWT.ReplaceAllStringFunc(out, func(m string) string {
		return redactedTag("jwt", len(m))
	})
	out = reBearer.ReplaceAllStringFunc(out, func(m string) string {
		// 保留 "Bearer " 前缀，只替换凭据本体。
		if i := strings.IndexByte(m, ' '); i > 0 {
			return m[:i+1] + redactedTag("bearer", len(m)-i-1)
		}
		return redactedTag("bearer", len(m))
	})
	out = reSKKey.ReplaceAllStringFunc(out, func(m string) string {
		return redactedTag("sk", len(m))
	})
	out = reRKey.ReplaceAllStringFunc(out, func(m string) string {
		if i := strings.IndexByte(m, '='); i > 0 {
			return m[:i+1] + redactedTag("rkey", len(m)-i-1)
		}
		return redactedTag("rkey", len(m))
	})
	out = reKeyValue.ReplaceAllStringFunc(out, func(m string) string {
		loc := reKeyValue.FindStringSubmatchIndex(m)
		if len(loc) != 6 || loc[4] < 0 {
			return m
		}
		// 只替换 value，保留 "secret:" / "api_key=" 这个可诊断的键名。
		return m[:loc[4]] + redactedTag("secret", loc[5]-loc[4]) + m[loc[5]:]
	})
	return out
}

// redactForMessages 是边界①：工具结果拼进 messages 之前。
// 与 redactForStore 分开命名不是为了实现不同，而是为了让两条边界都在源码里
// 看得见——只改一处时必须同时想到另一处。
func redactForMessages(text string) string { return redactSensitive(text) }

// redactForStore 是边界②：agent_steps.args / result 落库之前。
func redactForStore(text string) string { return redactSensitive(text) }

// redactAssistantToolCalls 清洗模型自己发出的工具调用参数。
//
// 真机事故 A 的形态是"读到什么就带什么"：模型把读到的 115 位密钥写进
// write_file 的 content，于是同一条密钥又通过 assistant.tool_calls 回到上下文。
// 工具结果和落库都已经洗过，模型自己的参数也要洗，否则同一条凭据能从第二个口子
// 流回来。这里返回副本，调用方手里的 ToolCall 仍保留原值用于去重与执行。
func redactAssistantToolCalls(msg *Message) *Message {
	if msg == nil || len(msg.ToolCalls) == 0 {
		return msg
	}
	clone := *msg
	clone.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
	for i, tc := range msg.ToolCalls {
		copied := tc
		copied.Function.Arguments = redactForMessages(tc.Function.Arguments)
		clone.ToolCalls[i] = copied
	}
	return &clone
}
