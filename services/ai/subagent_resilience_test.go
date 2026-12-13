package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/subagent"
)

// smallSubagentBudget 把子代理预算压到测试可控的范围。窗口走 provider
// 覆盖，确保 inputBudget 与运行时路径同源。
func smallSubagentBudget(t *testing.T, s *Service, window int) {
	t.Helper()
	p, err := s.models.CurrentProvider()
	if err != nil || p.Name == "" {
		t.Fatalf("当前 provider 不可用: %v", err)
	}
	s.models.SetContextWindow(p.Name, window)
	s.cfg.AI.MaxTokens = 100
}

func installReadTool(s *Service, result string) {
	tool := NewTool("workspace_read", "test", nil, nil, func(context.Context, map[string]interface{}) (string, error) {
		return result, nil
	})
	tool.Risk = RiskLow
	s.AddTool(tool)
}

// 注入一次 429：必须退避重试后继续，而不是终止任务。
func TestSubagentRetries429AndContinues(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	s.cfg.AI.SubagentRetryAttempts = 1
	s.cfg.AI.SubagentRetryBaseMS = 1

	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limit"}`)
			return
		}
		completeText(w, "429 之后恢复完成")
	})

	res, err := s.runSubagentTask(context.Background(), subagentRequest("跑一个任务", "1"))
	if err != nil {
		t.Fatalf("429 不应终止任务: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("应重试 1 次后成功, calls=%d", calls.Load())
	}
	if res.Outcome == subagent.StatusPartial || res.Outcome == subagent.StatusUndetermined {
		t.Fatalf("重试成功后不应是部分完成: %+v", res)
	}
	if !strings.Contains(res.Output, "429 之后恢复完成") {
		t.Fatalf("重试后的结论丢失: %q", res.Output)
	}
}

// 连续 N 次失败：终止但结论必须是 partial，且写清已完成什么、缺什么。
func TestSubagentConsecutiveFailuresReturnPartialWithProgress(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	s.cfg.AI.SubagentRetryAttempts = 1
	s.cfg.AI.SubagentRetryBaseMS = 1

	installReadTool(s, "TOOL-RESULT-MARKER")
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{callFor("workspace_read", `{}`, "read-1")}},
			}}})
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"still rate limited"}`)
	})

	res, err := s.runSubagentTask(context.Background(), subagentRequest("读点东西再总结", "1"))
	if err != nil {
		t.Fatalf("连续 429 不应返回 error 把任务作废: %v", err)
	}
	if res.Outcome != subagent.StatusPartial {
		t.Fatalf("连续失败后终态应为 partial, got %q", res.Outcome)
	}
	for _, want := range []string{"部分完成", "因限流中断", "429", "已完成 1 轮", "1 次工具调用", "缺：", "TOOL-RESULT-MARKER"} {
		if !strings.Contains(res.Summary+"\n"+res.Output, want) {
			t.Fatalf("部分完成结论缺少 %q:\nsummary=%q\noutput=%s", want, res.Summary, res.Output)
		}
	}
}

// 单条工具结果过大：截断后继续，不许直接终止；截断要带“原长度”留痕。
func TestSubagentOversizedToolResultIsTruncatedAndLoopContinues(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)

	huge := strings.Repeat("中", 200000)
	installReadTool(s, huge)

	var mu sync.Mutex
	var bodies []string
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		var body struct {
			Messages []Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		hasTool := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				hasTool = true
			}
		}
		if !hasTool {
			// 第一轮（以及可能的摘要调用）都先给一个工具调用，确保真的走到
			// “结果过大 → 截断 → 继续”的路径。
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{callFor("workspace_read", `{}`, "big-read")}},
			}}})
			return
		}
		completeText(w, "截断后继续完成")
	})
	smallSubagentBudget(t, s, 1500)

	res, err := s.runSubagentTask(context.Background(), subagentRequest("读一个巨大的文件", "1"))
	if err != nil {
		t.Fatalf("结果过大不应终止任务: %v", err)
	}
	if res.Outcome == subagent.StatusPartial || res.Outcome == subagent.StatusUndetermined {
		t.Fatalf("截断后应继续完成, got %q: %s", res.Outcome, res.Output)
	}
	if !strings.Contains(res.Output, "截断后继续完成") {
		t.Fatalf("结论丢失: %q", res.Output)
	}
	if !strings.Contains(res.Output, "【上下文处理】") || !strings.Contains(res.Output, "已截断") {
		t.Fatalf("成功结果也必须标注发生过截断: %q", res.Output)
	}
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, body := range bodies {
		if strings.Contains(body, "已截断") && strings.Contains(body, "原长度 200000") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("截断后的工具结果没有带“已截断/原长度”标注进入下一次模型请求")
	}
}

// 截断（无工具结果可截）与压缩都做完仍超限，才允许终止。
func TestPrepareSubagentContextTerminatesOnlyAfterDegrade(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)

	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		completeText(w, strings.Repeat("摘要", 1000))
	})
	smallSubagentBudget(t, s, 8000)

	blob := strings.Repeat("长", 3000)
	messages := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: blob},
		{Role: "assistant", Content: blob},
		{Role: "user", Content: blob},
		{Role: "assistant", Content: blob},
	}
	budget := s.inputBudget(context.Background())
	if budget <= 0 || budget >= 10000 {
		t.Fatalf("测试预算不符合预期: %d", budget)
	}

	prepared, notes, err := s.prepareSubagentContext(context.Background(), messages, budget*8/10)
	if !errors.Is(err, errSubagentContextOverflow) {
		t.Fatalf("截断+压缩后仍超限才应终止, err=%v tokens=%d", err, estimateMessageListTokens(prepared))
	}
	joined := strings.Join(notes, "；")
	if !strings.Contains(joined, "压缩") {
		t.Fatalf("压缩动作必须留痕: %q", notes)
	}
	if !strings.Contains(err.Error(), "已截断工具结果并压缩历史") {
		t.Fatalf("终止原因必须说明已做过的降级: %v", err)
	}
}

// 取消必须立刻终止，不能把 cancel 当网络抖动重试。
func TestSubagentCancelIsNotRetried(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	s.cfg.AI.SubagentRetryAttempts = 3
	s.cfg.AI.SubagentRetryBaseMS = 1

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		// 不依赖服务端感知断连：测试结束/取消后明确放行，避免 httptest.Close 挂住。
		select {
		case <-release:
		case <-r.Context().Done():
		}
		completeText(w, "late")
	})

	ctx, cancel := context.WithCancel(core.WithEvent(context.Background(), securityEvent("1", "", "取消任务")))
	result := make(chan error, 1)
	go func() {
		_, err := s.runSubagentTask(ctx, subagentRequest("一个会被取消的任务", "1"))
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("模型调用没有开始")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应返回 context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后任务没有立即终止")
	}
	if calls.Load() != 1 {
		t.Fatalf("取消不应重试, calls=%d", calls.Load())
	}
}

// 429 与 5xx 的退避策略必须区分：429 固定更长，5xx 指数退避，4xx 不重试。
func TestSubagentRetryDecisionClassifiesFailures(t *testing.T) {
	base := 100 * time.Millisecond
	cases := []struct {
		name    string
		err     error
		retry   bool
		class   string
		minWait time.Duration
	}{
		{"429", &modelHTTPError{status: 429, body: "x"}, true, "http_429", 400 * time.Millisecond},
		{"500", &modelHTTPError{status: 500, body: "x"}, true, "http_5xx", base},
		{"503", &modelHTTPError{status: 503, body: "x"}, true, "http_5xx", base},
		{"401", &modelHTTPError{status: 401, body: "x"}, false, "http_401", 0},
		{"空正文", errors.New("模型未返回可显示的正文"), true, "empty_output", base},
		{"解析失败", errors.New("解析 LLM 响应: bad"), true, "bad_response", base},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retry, delay, class := subagentRetryDecision(tc.err, base, 0)
			if retry != tc.retry || class != tc.class {
				t.Fatalf("retry=%v class=%q, want %v/%q", retry, class, tc.retry, tc.class)
			}
			if tc.retry && delay < tc.minWait {
				t.Fatalf("%s 退避 %v < %v", tc.name, delay, tc.minWait)
			}
		})
	}
}
