package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"syscall"
	"time"
)

// subagentModelFailure 把“这一次模型调用为什么失败”分类带到结论里。
// 终态文案必须能区分空返回、限流、网络和解析失败，不能只剩一句人话。
type subagentModelFailure struct {
	Class    string // http_429 / http_5xx / http_4xx / network / timeout / empty_output / bad_response / other
	Err      error
	Attempts int
}

func (e *subagentModelFailure) Error() string {
	return fmt.Sprintf("%s: %v", e.Class, e.Err)
}

func (e *subagentModelFailure) Unwrap() error { return e.Err }

func subagentFailureClassLabel(class string) string {
	switch class {
	case "http_429":
		return "HTTP 429 限流"
	case "http_5xx":
		return "服务端 5xx"
	case "http_4xx":
		return "HTTP 4xx（不可重试）"
	case "network":
		return "网络中断"
	case "timeout":
		return "请求超时"
	case "empty_output":
		return "模型空返回"
	case "bad_response":
		return "响应解析失败"
	}
	return "模型调用失败"
}

func (s *Service) subagentRetryCount() int {
	if s == nil || s.cfg == nil {
		return 2
	}
	n := s.cfg.AI.SubagentRetryAttempts
	switch {
	case n < 0:
		return 0
	case n == 0:
		return 2
	}
	return n
}

func (s *Service) subagentRetryBase() time.Duration {
	if s == nil || s.cfg == nil {
		return 800 * time.Millisecond
	}
	ms := s.cfg.AI.SubagentRetryBaseMS
	if ms < 0 {
		return 0
	}
	if ms == 0 {
		ms = 800
	}
	return time.Duration(ms) * time.Millisecond
}

// completeSubagent 是子代理唯一的模型调用入口。单次 429/5xx/网络/空正文
// 先退避重试；任务级取消与超时立即返回，绝不重试。
func (s *Service) completeSubagent(ctx context.Context, messages []Message, tools []Tool) (*Message, error) {
	retries := s.subagentRetryCount()
	base := s.subagentRetryBase()
	var last error
	for attempt := 0; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		msg, err := s.client.Complete(ctx, messages, tools)
		if err == nil {
			return msg, nil
		}
		// 任务级取消/超时不进重试：cancel 必须立刻终止。
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		retry, delay, class := subagentRetryDecision(err, base, attempt)
		last = err
		if !retry || attempt == retries {
			return nil, &subagentModelFailure{Class: class, Err: err, Attempts: attempt + 1}
		}
		log.Printf("[subagent] model_retry attempt=%d/%d class=%s delay_ms=%d",
			attempt+2, retries+1, class, delay.Milliseconds())
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, &subagentModelFailure{Class: "other", Err: last, Attempts: retries + 1}
}

// subagentRetryDecision 区分 429 与 5xx/网络：429 用固定更长退避（限流通常
// 需要更久的冷却），其余用指数退避。4xx（鉴权/参数）不重试。
func subagentRetryDecision(err error, base time.Duration, attempt int) (bool, time.Duration, string) {
	var httpErr *modelHTTPError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.status == 429:
			delay := base * 4
			if delay < 200*time.Millisecond {
				delay = 200 * time.Millisecond
			}
			return true, delay, "http_429"
		case httpErr.status >= 500:
			return true, retryBackoff(base, attempt), "http_5xx"
		default:
			return false, 0, fmt.Sprintf("http_%d", httpErr.status)
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return true, retryBackoff(base, attempt), "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED):
		return true, retryBackoff(base, attempt), "network"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true, retryBackoff(base, attempt), "timeout"
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "模型未返回可显示的正文"),
		strings.Contains(text, "llm 无响应"):
		return true, retryBackoff(base, attempt), "empty_output"
	case strings.Contains(text, "解析 llm 响应"),
		strings.Contains(text, "响应在json完成前断开"):
		return true, retryBackoff(base, attempt), "bad_response"
	case strings.Contains(text, "调用 llm api"):
		return true, retryBackoff(base, attempt), "network"
	}
	return false, 0, "other"
}

func retryBackoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 10 * time.Millisecond
	}
	delay := base
	for i := 0; i < attempt; i++ {
		delay *= 2
		if delay >= 8*time.Second {
			return 8 * time.Second
		}
	}
	if delay < 10*time.Millisecond {
		delay = 10 * time.Millisecond
	}
	return delay
}

func subagentFailureText(err error) string {
	var failure *subagentModelFailure
	if errors.As(err, &failure) {
		return fmt.Sprintf("%s（已尝试 %d 次）: %s",
			subagentFailureClassLabel(failure.Class), failure.Attempts, truncateRunes(failure.Err.Error(), 300))
	}
	return "模型调用失败: " + truncateRunes(err.Error(), 300)
}
