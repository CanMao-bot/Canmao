package ai

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/provider"
)

type modelTransportFunc func(*http.Request) (*http.Response, error)

func (fn modelTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestModelRetriesConnectionInterruptionWithSameRequest(t *testing.T) {
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	var bodies []string
	client.http.Transport = modelTransportFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			return nil, io.EOF
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"once","type":"function","function":{"name":"example","arguments":"{}"}}]}}]}`))}, nil
	})
	msg, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
	if err != nil || len(msg.ToolCalls) != 1 {
		t.Fatalf("%+v %v", msg, err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatal("重试修改了请求或次数错误")
	}
}

type interruptedModelBody struct{}

func (interruptedModelBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (interruptedModelBody) Close() error             { return nil }

func TestModelRetriesTruncatedResponseWithinAttemptLimit(t *testing.T) {
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	calls := 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: interruptedModelBody{}}, nil
	})
	_, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || calls != modelRequestAttempts || !strings.Contains(err.Error(), "已自动重试3次") {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestModelRecoversAfterTwoConsecutiveEOFs(t *testing.T) {
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	calls := 0
	var firstBody string
	client.http.Transport = modelTransportFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		if calls == 0 {
			firstBody = string(body)
		} else if string(body) != firstBody {
			t.Fatal("changed inference request during recovery")
		}
		calls++
		if calls < 3 {
			return nil, io.EOF
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"recovered"}}]}`))}, nil
	})
	msg, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
	if err != nil || calls != 3 || msg.TextContent() != "recovered" {
		t.Fatal(msg, err, calls)
	}
}

func TestModelRetriesEmptyOrUnfinishedJSONButNotCompleteInvalidOutput(t *testing.T) {
	for _, broken := range []string{"", " \n ", `{"choices":[`, `{"choices":[{"message":{"content":"partial`} {
		t.Run(broken, func(t *testing.T) {
			client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Timeout: 3})
			calls := 0
			client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
				calls++
				body := broken
				if calls == 2 {
					body = `{"choices":[{"message":{"role":"assistant","content":"complete"}}]}`
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			msg, err := client.Complete(context.Background(), nil, nil)
			if err != nil || calls != 2 || msg.TextContent() != "complete" {
				t.Fatal(msg, err, calls)
			}
		})
	}
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Timeout: 3})
	calls := 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})
	if _, err := client.Complete(context.Background(), nil, nil); err == nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestModelRetryBudgetAndTLSFailures(t *testing.T) {
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Timeout: 3})
	calls := 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, io.EOF })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := client.Complete(ctx, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 || time.Since(started) > time.Second {
		t.Fatal(err, calls)
	}
	calls = 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, x509.UnknownAuthorityError{} })
	if _, err := client.Complete(context.Background(), nil, nil); err == nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestRecoveryUsesFreshTransportAndProxyPoolIsReused(t *testing.T) {
	client := NewClient(&core.AIConfig{Timeout: 3})
	proxy := client.clientForProxy("http://proxy.invalid:8080")
	if client.clientForProxy("http://proxy.invalid:8080") != proxy {
		t.Fatal("proxy pool recreated every turn")
	}
	if client.clientForProxy("") != client.http {
		t.Fatal("direct requests lost default pool")
	}
	tr := proxy.Transport.(*http.Transport)
	if !tr.ForceAttemptHTTP2 || tr.TLSHandshakeTimeout <= 0 || tr.IdleConnTimeout <= 0 {
		t.Fatal("missing default transport safeguards")
	}
	recovery, closeRecovery := freshModelClient(proxy)
	defer closeRecovery()
	fresh := recovery.Transport.(*http.Transport)
	if recovery == proxy || fresh == tr || !fresh.DisableKeepAlives || tr.DisableKeepAlives {
		t.Fatal("recovery reused or mutated original transport")
	}
	req := &http.Request{URL: &url.URL{Scheme: "https", Host: "model.invalid"}}
	before, _ := tr.Proxy(req)
	after, _ := fresh.Proxy(req)
	if before.String() != after.String() {
		t.Fatal("recovery changed proxy route")
	}
	for _, p := range client.proxyClients {
		p.CloseIdleConnections()
	}
}

func TestInferenceRecoveryDoesNotReplayCompletedTools(t *testing.T) {
	s := securityFixture(t)
	var calls, effects atomic.Int32
	var previous string
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{"message": map[string]interface{}{"role": "assistant", "tool_calls": []ToolCall{callFor("retry_effect", "{}", "once")}}}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if call == 2 {
			previous = string(body)
		} else if previous != string(body) {
			t.Error("followup request changed during recovery")
		}
		if call < 4 {
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			connection.Close()
			return
		}
		completeText(w, "recovered after tool")
	})
	tool := NewTool("retry_effect", "test", nil, nil, func(context.Context, map[string]interface{}) (string, error) { effects.Add(1); return "done", nil })
	tool.Risk = RiskLow
	s.AddTool(tool)
	ev := securityEvent("3", "", "execute once")
	ev.MessageID = "100"
	if !s.Handle(context.Background(), s.bot, ev) {
		t.Fatal("message not handled")
	}
	if effects.Load() != 1 || calls.Load() != 4 {
		t.Fatal("tool replay or incomplete recovery", effects.Load(), calls.Load())
	}
	s.Handle(context.Background(), s.bot, ev)
	if effects.Load() != 1 || calls.Load() != 4 {
		t.Fatal("completed message replayed")
	}
}

func TestModelListRecoversFromConnectionEOF(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			connection, _, _ := w.(http.Hijacker).Hijack()
			connection.Close()
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/models" {
			t.Error("wrong model list request")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
	}))
	defer server.Close()
	registry := NewModelRegistry(&core.AIConfig{})
	models, err := registry.FetchFor(context.Background(), &provider.Provider{Name: "test", BaseURL: server.URL})
	if err != nil || calls != 2 || len(models) != 1 || models[0].ID != "test-model" {
		t.Fatal(models, err, calls)
	}
}

func TestModelDoesNotRetryHTTPRejectionOrInvalidJSON(t *testing.T) {
	// B24b：429/5xx 改为退避重试，其余 HTTP 拒绝仍然只发一次。
	for _, status := range []int{400, 401, 403} {
		client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
		calls := 0
		client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("invalid"))}, nil
		})
		_, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
		if err == nil || calls != 1 {
			t.Fatalf("status=%d calls=%d err=%v", status, calls, err)
		}
	}
	// 200 但正文是完整非法 JSON：不是瞬时故障，重试没有意义。
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	calls := 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("invalid"))}, nil
	})
	_, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
	if err == nil || calls != 1 {
		t.Fatalf("200/invalid calls=%d err=%v", calls, err)
	}
}

func TestModelRetryHonorsCancellation(t *testing.T) {
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	client.http.Transport = modelTransportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, io.EOF
	})
	_, err := client.Complete(ctx, []Message{NewTextMessage("user", "hello")}, nil)
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
