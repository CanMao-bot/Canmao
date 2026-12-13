package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"syscall"
	"time"
)

const modelRequestAttempts = 4

// 限流与 5xx 的退避预算：起始 2s、指数翻倍、封顶 30s；重试 3 次（共 4 次尝试）。
// B24b：429 曾经完全不重试，一次瞬时限流就把整轮当失败，前面的 token 全白花。
// 写成变量而不是常量，测试才能把退避压到毫秒级而不用真等 14 秒。
var (
	modelRateLimitBase = 2 * time.Second
	modelRateLimitMax  = 30 * time.Second
)

// 重试原因标签：留痕与 partial 文案都靠它区分“限流/服务端/连接”。
const (
	retryReasonConnection = "connection_interrupted"
	retryReasonRateLimit  = "rate_limited"
	retryReasonServer     = "server_error"
)

// Only incomplete transport responses are retried. This boundary returns one
// complete model message and never executes or replays Agent/tool operations.
func requestModel(ctx context.Context, client *http.Client, endpoint, apiKey string, body []byte) ([]byte, error) {
	return requestModelMethod(ctx, client, http.MethodPost, endpoint, apiKey, body)
}

func requestModelMethod(ctx context.Context, client *http.Client, method, endpoint, apiKey string, body []byte) ([]byte, error) {
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	activeClient := client
	for attempt := 0; attempt < modelRequestAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if observe, ok := ctx.Value(usageRetryKey{}).(func(error)); ok {
			observe(nil)
		}
		data, err := requestModelOnce(ctx, activeClient, method, endpoint, apiKey, body)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return data, nil
		}
		reason, retry, delay := modelRetryDecision(err, attempt)
		if !retry {
			// 400/401/403、上下文超限、响应本身不合法：重试只会把同一份错误
			// 再花一次额度，立即返回，由上层落 partial。
			return nil, err
		}
		if attempt == modelRequestAttempts-1 {
			return nil, modelRetryFailure(reason, attempt, err)
		}
		if reason != retryReasonConnection {
			// 剩余预算连一次退避都撑不起时立刻收手，并把“限流/5xx”这个
			// 真实原因交回上层；否则会把它伪装成 ctx 超时，partial 文案
			// 就再也说不清是限流还是网络。
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
				return nil, modelRetryFailure(reason, attempt, err)
			}
		}
		if reason == retryReasonConnection && attempt == 0 {
			// 连接中断只换一次新 transport（旧连接池已脏）；限流不需要。
			var closeRecovery func()
			activeClient, closeRecovery = freshModelClient(client)
			defer closeRecovery()
		}
		if observe, ok := ctx.Value(usageRetryKey{}).(func(error)); ok {
			observe(err)
		}
		log.Printf("[ai] model_retry attempt=%d reason=%s backoff_ms=%d", attempt+2, reason, delay.Milliseconds())
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, fmt.Errorf("LLM 请求未完成")
}

// modelRetryDecision 是 HTTP 边界的唯一重试判定。只有“等一会儿可能就好了”
// 的失败才重试：429 限流、5xx、连接中断。401/403（凭据）、400（请求本身错）、
// 上下文超限都在 default 分支立即返回；ctx 取消由调用点先行拦截。
func modelRetryDecision(err error, attempt int) (reason string, retry bool, delay time.Duration) {
	var httpErr *modelHTTPError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.status == http.StatusTooManyRequests:
			return retryReasonRateLimit, true, retryBackoffCapped(modelRateLimitBase, attempt, modelRateLimitMax)
		case httpErr.status >= 500 && httpErr.status <= 599:
			return retryReasonServer, true, retryBackoffCapped(modelRateLimitBase, attempt, modelRateLimitMax)
		default:
			return "", false, 0
		}
	}
	if modelConnectionInterrupted(err) {
		// 连接中断沿用原来的短退避（250ms 起）：换 transport 后通常立刻恢复。
		return retryReasonConnection, true, 250 * time.Millisecond * time.Duration(1<<uint(attempt))
	}
	return "", false, 0
}

// modelRetryFailure 生成“重试后仍失败”的最终错误。retries 是真正做过的
// 重试次数，文案必须如实（不能把没做的重试说成做过）。
func modelRetryFailure(reason string, retries int, err error) error {
	suffix := fmt.Sprintf("已自动重试%d次仍失败", retries)
	switch reason {
	case retryReasonRateLimit:
		return fmt.Errorf("因限流中断：429 限流，%s，请稍后再试: %w", suffix, err)
	case retryReasonServer:
		return fmt.Errorf("模型服务 5xx，%s: %w", suffix, err)
	default:
		return fmt.Errorf("模型服务连接中断，%s，请检查提供商或代理连接: %w", suffix, err)
	}
}

func modelConnectionInterrupted(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED)
}

func requestModelOnce(ctx context.Context, client *http.Client, method, endpoint, apiKey string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用 LLM API: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &modelHTTPError{status: resp.StatusCode, body: string(data)}
	}
	if err != nil {
		return nil, fmt.Errorf("读取 LLM 响应: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("模型服务返回空响应: %w", io.ErrUnexpectedEOF)
	}
	if !json.Valid(data) {
		var raw json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil && strings.Contains(err.Error(), "unexpected end of JSON input") {
			return nil, fmt.Errorf("模型响应在JSON完成前断开: %w", io.ErrUnexpectedEOF)
		}
	}
	return data, nil
}

type modelHTTPError struct {
	status int
	body   string
}

func (e *modelHTTPError) Error() string {
	return fmt.Sprintf("LLM API 返回 %d: %s", e.status, e.body)
}
