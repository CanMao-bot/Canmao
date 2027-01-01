package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/subagent"
)

// Fixtures are usage excerpts downloaded from official response examples,
// with numeric values preserved (2026-12-10), not invented response shapes:
// openai: https://raw.githubusercontent.com/openai/openai-openapi/master/openapi.yaml
// deepseek: https://api-docs.deepseek.com/api/create-chat-completion
// dashscope AND Anthropic-compatible Messages response:
// https://help.aliyun.com/zh/model-studio/context-cache
// The latter documents the Anthropic denominator explicitly. Native Claude
// endpoint is not implemented by this repo; fixtures test normalization only.
// anthropic_sdk.json transcribes actual SDK Usage attributes printed by the
// Anthropic cookbook, Example 2 Turn 2, preserving all four recorded numbers:
// https://github.com/anthropics/anthropic-cookbook/blob/bfe50e59dbb4f5546a0af9ca36ebb77e637c9ce1/misc/prompt_caching.ipynb
// Its print_usage helper reads input_tokens/output_tokens and
// cache_creation_input_tokens/cache_read_input_tokens directly from response.usage.
func TestNormalizeOfficialUsageSamples(t *testing.T) {
	cases := []struct {
		name string
		want core.ModelTokens
	}{
		{"openai", core.ModelTokens{Prompt: 19, Cached: 0, CacheWrite: -1, Completion: 10, Reasoning: 0, Total: 29, RawShape: "openai"}},
		{"dashscope", core.ModelTokens{Prompt: 3019, Cached: 2048, CacheWrite: -1, Completion: 104, Reasoning: -1, Total: 3123, RawShape: "openai"}},
		{"deepseek", core.ModelTokens{Prompt: 7, Cached: 0, CacheWrite: -1, Completion: 11, Reasoning: -1, Total: 18, RawShape: "deepseek"}},
		{"anthropic_compatible", core.ModelTokens{Prompt: 1618, Cached: 1536, CacheWrite: 0, Completion: 14, Reasoning: -1, Total: -1, RawShape: "anthropic"}},
		{"anthropic_sdk", core.ModelTokens{Prompt: 187402, Cached: 187361, CacheWrite: 38, Completion: 272, Reasoning: -1, Total: -1, RawShape: "anthropic"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/usage/" + tc.name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			if got := normalizeUsage(raw); got != tc.want {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestUsageUnknownAndDenominator(t *testing.T) {
	for _, raw := range []string{"", "null", "{}"} {
		if got := normalizeUsage(json.RawMessage(raw)); got != core.UnknownModelTokens() {
			t.Fatalf("%s: %+v", raw, got)
		}
	}
	u := normalizeUsage(json.RawMessage(`{"prompt_tokens":null,"completion_tokens":"bad","total_tokens":-2,"prompt_tokens_details":{"cached_tokens":0}}`))
	if u.Prompt != -1 || u.Completion != -1 || u.Total != -1 || u.CacheWrite != -1 || u.Reasoning != -1 || u.Cached != 0 {
		t.Fatalf("unknown/zero conflated: %+v", u)
	}
	// Synthetic arithmetic edge, additional to the unmodified official samples:
	// Prompt includes cache writes, NOT merely uncached + cache reads.
	u = normalizeUsage(json.RawMessage(`{"input_tokens":100,"cache_read_input_tokens":300,"cache_creation_input_tokens":600,"output_tokens":20}`))
	if u.Prompt != 1000 || u.Cached != 300 || u.CacheWrite != 600 || u.Total != -1 || float64(u.Cached)/float64(u.Prompt) != 0.3 {
		t.Fatalf("denominator excludes writes: %+v", u)
	}
	u = normalizeUsage(json.RawMessage(`{"input_tokens":100,"cache_read_input_tokens":300}`))
	if u.Prompt != -1 || u.CacheWrite != -1 {
		t.Fatalf("missing write became zero: %+v", u)
	}
	u = normalizeUsage(json.RawMessage(`{"prompt_cache_hit_tokens":300,"prompt_cache_miss_tokens":100}`))
	if u.Prompt != 400 {
		t.Fatalf("DeepSeek denominator: %+v", u)
	}
	// DashScope explicit-cache extension is documented at the same official
	// context-cache source: prompt_tokens_details.cache_creation_input_tokens.
	u = normalizeUsage(json.RawMessage(`{"prompt_tokens":2000,"prompt_tokens_details":{"cached_tokens":0,"cache_creation_input_tokens":1605}}`))
	if u.CacheWrite != 1605 || u.Prompt != 2000 {
		t.Fatalf("DashScope writes counted twice or lost: %+v", u)
	}
}

func TestUsageQueueNeverWaitsForWriterAndCountsLoss(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	r := newUsageRecorder(1, func(core.ModelUsage) error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return errors.New("private error must not be logged")
	})
	r.submit(core.ModelUsage{})
	<-entered
	done := make(chan struct{})
	go func() { r.submit(core.ModelUsage{}); r.submit(core.ModelUsage{}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("submit blocked on writer")
	}
	if r.dropped.Load() != 1 {
		t.Fatalf("dropped=%d", r.dropped.Load())
	}
	close(release)
	r.close()
	r.close()
	if r.writeErrors.Load() != 2 {
		t.Fatalf("write errors=%d", r.writeErrors.Load())
	}
	r.submit(core.ModelUsage{})
	if r.dropped.Load() != 2 {
		t.Fatal("closed queue loss uncounted")
	}
}

func collectUsage(t *testing.T, c *Client) (*usageRecorder, *[]core.ModelUsage) {
	t.Helper()
	var events []core.ModelUsage
	r := newUsageRecorder(32, func(e core.ModelUsage) error { events = append(events, e); return nil })
	c.usage = r
	t.Cleanup(r.close)
	return r, &events
}

func TestUsageCompleteSuccessMissingAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		failed     bool
		prompt     int64
		class      string
	}{
		{"success", `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":50}}}`, 200, false, 100, ""},
		{"missing", `{"choices":[{"message":{"content":"ok"}}]}`, 200, false, -1, ""},
		{"http", `{"error":"private provider body"}`, 429, true, -1, "http"},
		{"empty choices", `{"choices":[],"usage":{"prompt_tokens":40}}`, 200, true, 40, "response_or_request"},
		{"invalid JSON", `garbage`, 200, true, -1, "response_or_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			c := NewClient(&core.AIConfig{BaseURL: srv.URL, Model: "local", Timeout: 2})
			r, events := collectUsage(t, c)
			ctx := WithSessionMode(core.WithUsageSession(context.Background(), 42), ModeCode)
			_, err := c.Complete(ctx, nil, nil)
			if (err != nil) != tc.failed {
				t.Fatalf("err=%v", err)
			}
			r.close()
			if len(*events) != 1 {
				t.Fatalf("events=%+v", *events)
			}
			e := (*events)[0]
			if e.SessionID != 42 || e.Mode != ModeCode || e.Model != "local" || e.Provider != "config" || e.Failed != tc.failed || e.Prompt != tc.prompt || e.ErrorClass != tc.class {
				t.Fatalf("event=%+v", e)
			}
		})
	}
}

func TestUsageRetriesAreSeparateAttempts(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
			return
		}
		completeText(w, "ok")
	}))
	defer srv.Close()
	c := NewClient(&core.AIConfig{BaseURL: srv.URL, Timeout: 2})
	r, events := collectUsage(t, c)
	if _, err := c.Complete(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	r.close()
	if len(*events) != 2 || !(*events)[0].Failed || (*events)[0].ErrorClass != "transport" || (*events)[1].Failed {
		t.Fatalf("events=%+v", *events)
	}
}

func TestUsageVisionAndSubagentShareRecorder(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	s.cfg.Memory.VisionModel = "local-vision"
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "ok") })
	ses, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	r, events := collectUsage(t, s.client)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "test"))
	if got := s.describeImages(ctx, []string{"data:image/png;base64,AA=="}); got != "ok" {
		t.Fatal(got)
	}
	_, err = s.runSubagentTask(context.Background(), subagent.RunRequest{Task: "test", ActorID: "1", Scope: subagent.Scope{Kind: "private", UserID: "1"}, Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.close()
	if len(*events) != 2 {
		t.Fatalf("events=%+v", *events)
	}
	for _, e := range *events {
		if e.SessionID != ses.ID || e.Mode != ModeCode || e.Provider != "default" || e.Prompt != -1 {
			t.Fatalf("event=%+v", e)
		}
	}
	if !reflect.DeepEqual([]string{(*events)[0].Model, (*events)[1].Model}, []string{"local-vision", s.models.Current()}) {
		t.Fatalf("model mismatch: %+v", *events)
	}
}
