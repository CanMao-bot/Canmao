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

// ModelUsage is one HTTP inference attempt, including failed retry attempts.
// SessionID=0 denotes an auxiliary call with no known session, never a fake ID.
type ModelUsage struct {
	TS                    int64
	SessionID             int64
	Mode, Provider, Model string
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
