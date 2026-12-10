package ai

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"gobot/core"
)

// normalizeUsage accepts provider usage objects, not response text. Missing,
// null, negative or malformed fields stay unknown; explicit zero stays zero.
func normalizeUsage(raw json.RawMessage) core.ModelTokens {
	u := core.UnknownModelTokens()
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return u
	}
	read := func(m map[string]json.RawMessage, name string) int64 {
		var n *int64
		if json.Unmarshal(m[name], &n) != nil || n == nil || *n < 0 {
			return -1
		}
		return *n
	}
	add := func(a, b int64) int64 {
		if a < 0 || b < 0 {
			return -1
		}
		return a + b
	}
	u.RawShape = "openai"
	u.Prompt, u.Completion, u.Total = read(fields, "prompt_tokens"), read(fields, "completion_tokens"), read(fields, "total_tokens")
	var details map[string]json.RawMessage
	if json.Unmarshal(fields["prompt_tokens_details"], &details) == nil {
		u.Cached = read(details, "cached_tokens")
		u.CacheWrite = read(details, "cache_creation_input_tokens")
	}
	if json.Unmarshal(fields["completion_tokens_details"], &details) == nil {
		u.Reasoning = read(details, "reasoning_tokens")
	}
	if _, ok := fields["prompt_cache_hit_tokens"]; ok {
		u.RawShape = "deepseek"
		u.Cached = read(fields, "prompt_cache_hit_tokens")
		if u.Prompt < 0 {
			u.Prompt = add(u.Cached, read(fields, "prompt_cache_miss_tokens"))
		}
	}
	if _, ok := fields["input_tokens"]; ok {
		u.RawShape = "anthropic"
		u.Cached, u.CacheWrite = read(fields, "cache_read_input_tokens"), read(fields, "cache_creation_input_tokens")
		// Denominator includes cache creation: input_tokens + cache_read + cache_creation.
		// An absent component makes this denominator unknown, never implicitly zero.
		u.Prompt = add(add(read(fields, "input_tokens"), u.Cached), u.CacheWrite)
		u.Completion = read(fields, "output_tokens")
		// total_tokens is not part of native Messages usage. Keep it unknown
		// when absent rather than inventing a provider-reported total.
	}
	return u
}

// usageRecorder is bounded; submit never waits on SQLite or a worker. Close
// drains accepted samples. Failed writes and overflow remain visible counters.
type usageRecorder struct {
	mu                   sync.RWMutex
	closed               bool
	queue                chan core.ModelUsage
	done                 chan struct{}
	dropped, writeErrors atomic.Uint64
}

func newUsageRecorder(size int, write func(core.ModelUsage) error) *usageRecorder {
	if size < 1 {
		size = 256
	}
	r := &usageRecorder{queue: make(chan core.ModelUsage, size), done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for event := range r.queue {
			if err := write(event); err != nil {
				r.writeErrors.Add(1)
				log.Printf("[usage] write_failed") // no provider response/error text
			}
		}
	}()
	return r
}

func (r *usageRecorder) submit(e core.ModelUsage) {
	if r == nil {
		return
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		r.dropped.Add(1)
		return
	}
	select {
	case r.queue <- e:
	default:
		r.dropped.Add(1)
	}
}

func (r *usageRecorder) close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	r.mu.Unlock()
	<-r.done
}

type usageRetryKey struct{}

func usageErrorClass(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if modelConnectionInterrupted(err) {
		return "transport"
	}
	var status *modelHTTPError
	if errors.As(err, &status) {
		return "http"
	}
	return "response_or_request"
}

func (s *Service) usageScope(ctx context.Context) (int64, string) {
	id, mode := core.UsageSession(ctx), ModeFromContext(ctx)
	if s.session != nil {
		var sesMode string
		if id != 0 {
			if ses, err := s.session.Get(id); err == nil && ses != nil {
				sesMode = s.modeForSession(ses)
			} else if err != nil {
				log.Printf("[usage] scope_read_failed")
			}
		} else if ev := core.EventFrom(ctx); ev != nil {
			scope, gid, uid := s.sessionScope(ev)
			if ses, err := s.session.Lookup(scope, gid, uid); err == nil && ses != nil {
				id, sesMode = ses.ID, s.modeForSession(ses)
			} else if err != nil {
				log.Printf("[usage] scope_read_failed")
			}
		}
		if sesMode != "" {
			mode = sesMode
		}
	}
	if mode == "" {
		mode = s.defaultMode()
	}
	return id, mode
}

func usageEvent(ctx context.Context, c *Client, provider, model string) core.ModelUsage {
	id, mode := core.UsageSession(ctx), ModeFromContext(ctx)
	if c.usageScope != nil {
		id, mode = c.usageScope(ctx)
	}
	if mode != ModeCode {
		mode = ModeWork
	}
	return core.ModelUsage{TS: time.Now().Unix(), SessionID: id, Mode: mode, Provider: provider, Model: model, ModelTokens: core.UnknownModelTokens()}
}
