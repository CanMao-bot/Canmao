package core

import "context"

// ModelTokens contains counts only. -1 means the provider did not report a field.
// Prompt includes ALL input tokens, including cache reads AND cache writes.
// OpenAI/DashScope/DeepSeek prompt_tokens already includes cached input;
// Anthropic input_tokens excludes both, so normalization must add them.
type ModelTokens struct {
	Prompt, Cached, CacheWrite, Completion, Reasoning, Total int64
	RawShape                                                 string // allowlisted shape name, never a raw response or prompt
}

func UnknownModelTokens() ModelTokens {
	return ModelTokens{-1, -1, -1, -1, -1, -1, "missing"}
}

// 调用类别由程序在发起处标注，永远不由模型填写。
// 空串只属于 B21 之前落库的历史行(未知类别)，不得当作 main 统计。
const (
	UsageCategoryMain     = "main"       // 主对话(回复用户的那条链路)
	UsageCategorySubagent = "subagent"   // 内部子代理的独立对话
	UsageCategoryAux      = "aux:"       // 辅助调用前缀，后接用途
	UsageCategoryUnknown  = ""           // 旧数据/未标注
)

// ModelUsage is one HTTP inference attempt, including failed retry attempts.
// SessionID=0 denotes an auxiliary call with no known session, never a fake ID.
type ModelUsage struct {
	TS                    int64
	SessionID             int64
	Mode, Provider, Model string
	Category              string // main / subagent / aux:<用途>；空=未知类别
	ModelTokens
	Failed     bool
	ErrorClass string // fixed category; never an error body or credentials
}

type usageSessionKey struct{}

func WithUsageSession(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, usageSessionKey{}, id)
}

func UsageSession(ctx context.Context) int64 {
	id, _ := ctx.Value(usageSessionKey{}).(int64)
	return id
}
