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
		if !modelConnectionInterrupted(err) {
			return nil, err
		}
		if attempt == modelRequestAttempts-1 {
			return nil, fmt.Errorf("模型服务连接中断，已自动重试%d次，请检查提供商或代理连接: %w", attempt, err)
		}
		if attempt == 0 {
			var closeRecovery func()
			activeClient, closeRecovery = freshModelClient(client)
			defer closeRecovery()
		}
		if observe, ok := ctx.Value(usageRetryKey{}).(func(error)); ok {
			observe(err)
		}
		delay := 250 * time.Millisecond * time.Duration(1<<attempt)
		log.Printf("[ai] model_retry attempt=%d reason=connection_interrupted backoff_ms=%d", attempt+2, delay.Milliseconds())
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
