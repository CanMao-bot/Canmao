package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
)

// fastModelRetryBudget 把 429/5xx 的退避压到毫秒级：断言的是“重试了几次、
// 为什么重试”，不是真等 14 秒。测试之间没有 t.Parallel，恢复是安全的。
func fastModelRetryBudget(t *testing.T) {
	t.Helper()
	oldBase, oldMax := modelRateLimitBase, modelRateLimitMax
	modelRateLimitBase, modelRateLimitMax = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { modelRateLimitBase, modelRateLimitMax = oldBase, oldMax })
}

func rateLimitResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(body))}
}

// 一次 429 → 退避后重试成功，任务不终止；重试必须复用同一份请求体。
func TestModelRetriesRateLimitThenSucceeds(t *testing.T) {
	fastModelRetryBudget(t)
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	var calls atomic.Int32
	var bodies []string
	client.http.Transport = modelTransportFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(body))
		if calls.Add(1) == 1 {
			return rateLimitResponse(`{"error":"Allocated quota exceeded"}`), nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"message":{"role":"assistant","content":"限流之后恢复完成"}}]}`))}, nil
	})
	msg, err := client.Complete(context.Background(), []Message{NewTextMessage("user", "hello")}, nil)
	if err != nil || msg.TextContent() != "限流之后恢复完成" {
		t.Fatalf("429 重试后应成功: msg=%v err=%v", msg, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("应只重试 1 次, calls=%d", calls.Load())
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatal("重试修改了请求体")
	}
}

// 5xx 与 429 走同一套指数退避，但不共享“限流”这个原因标签。
func TestModelRetriesServerErrorThenSucceeds(t *testing.T) {
	fastModelRetryBudget(t)
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	calls := 0
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls < 3 {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("bad gateway"))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"message":{"role":"assistant","content":"recovered"}}]}`))}, nil
	})
	msg, err := client.Complete(context.Background(), nil, nil)
	if err != nil || msg.TextContent() != "recovered" || calls != 3 {
		t.Fatalf("5xx 应指数退避重试: calls=%d msg=%v err=%v", calls, msg, err)
	}
}

// 持续 429：重试上限后失败，错误必须点明“因限流中断”，而不是伪装成网络/超时。
func TestModelRateLimitExhaustionKeepsRateLimitReason(t *testing.T) {
	fastModelRetryBudget(t)
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
	var calls atomic.Int32
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return rateLimitResponse(`{"error":"Allocated quota exceeded"}`), nil
	})
	_, err := client.Complete(context.Background(), nil, nil)
	if err == nil {
		t.Fatal("持续 429 必须失败")
	}
	if int(calls.Load()) != modelRequestAttempts {
		t.Fatalf("应重试到上限 %d 次, calls=%d", modelRequestAttempts, calls.Load())
	}
	for _, want := range []string{"因限流中断", "429", "已自动重试3次"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("最终错误缺少 %q: %v", want, err)
		}
	}
	var httpErr *modelHTTPError
	if !errors.As(err, &httpErr) || httpErr.status != http.StatusTooManyRequests {
		t.Fatalf("429 分类在包装后丢失: %v", err)
	}
}

// 401/403（凭据）与 400（请求本身错，含上下文超限）绝不重试：
// 重试只会再花一次额度，还会把配置错误拖成超时。
func TestModelDoesNotRetryAuthOrBadRequest(t *testing.T) {
	fastModelRetryBudget(t)
	cases := []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"error":"invalid api key"}`},
		{http.StatusForbidden, `{"error":"forbidden"}`},
		{http.StatusBadRequest, `{"error":"maximum context length is 64000 tokens"}`},
	}
	for _, tc := range cases {
		client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 3})
		calls := 0
		client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		_, err := client.Complete(context.Background(), nil, nil)
		if err == nil || calls != 1 {
			t.Fatalf("status=%d 不应重试: calls=%d err=%v", tc.status, calls, err)
		}
		if strings.Contains(err.Error(), "已自动重试") {
			t.Fatalf("status=%d 不得声称重试过: %v", tc.status, err)
		}
	}
}

// ctx 取消：第一次 429 之后就返回，绝不进入退避等待（calls==1 即证明没重试）。
func TestModelRateLimitRetryHonorsCancellation(t *testing.T) {
	fastModelRetryBudget(t)
	client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Model: "test", Timeout: 30})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	client.http.Transport = modelTransportFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		cancel()
		return rateLimitResponse(`{"error":"rate limit"}`), nil
	})
	_, err := client.Complete(ctx, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应返回 context.Canceled, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("取消不应重试, calls=%d", calls.Load())
	}
}

// 退避边界：429/5xx/连接中断可重试，401/403/400/未知错误不可重试。
func TestModelRetryDecisionBoundaries(t *testing.T) {
	type want struct {
		reason string
		retry  bool
	}
	cases := []struct {
		name string
		err  error
		want want
	}{
		{"429", &modelHTTPError{status: 429, body: "x"}, want{retryReasonRateLimit, true}},
		{"500", &modelHTTPError{status: 500, body: "x"}, want{retryReasonServer, true}},
		{"503", &modelHTTPError{status: 503, body: "x"}, want{retryReasonServer, true}},
		{"401", &modelHTTPError{status: 401, body: "x"}, want{"", false}},
		{"403", &modelHTTPError{status: 403, body: "x"}, want{"", false}},
		{"400-context", &modelHTTPError{status: 400, body: "maximum context length"}, want{"", false}},
		{"eof", io.EOF, want{retryReasonConnection, true}},
		{"unexpected-eof", io.ErrUnexpectedEOF, want{retryReasonConnection, true}},
		{"other", errors.New("boom"), want{"", false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, retry, _ := modelRetryDecision(tc.err, 0)
			if reason != tc.want.reason || retry != tc.want.retry {
				t.Fatalf("reason=%q retry=%v, want %q/%v", reason, retry, tc.want.reason, tc.want.retry)
			}
		})
	}
}

// 退避曲线：2s 起、翻倍、30s 封顶；连接中断仍是 250ms 起的短退避。
func TestModelRetryBackoffCurve(t *testing.T) {
	oldBase, oldMax := modelRateLimitBase, modelRateLimitMax
	modelRateLimitBase, modelRateLimitMax = 2*time.Second, 30*time.Second
	defer func() { modelRateLimitBase, modelRateLimitMax = oldBase, oldMax }()

	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{{0, 2 * time.Second}, {1, 4 * time.Second}, {2, 8 * time.Second}, {3, 16 * time.Second}, {4, 30 * time.Second}} {
		if got := retryBackoffCapped(modelRateLimitBase, tc.attempt, modelRateLimitMax); got != tc.want {
			t.Fatalf("attempt=%d backoff=%v want %v", tc.attempt, got, tc.want)
		}
	}
	_, _, delay := modelRetryDecision(io.EOF, 1)
	if delay != 500*time.Millisecond {
		t.Fatalf("连接中断退避被改动: %v", delay)
	}
}
