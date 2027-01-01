package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
)

// 平台/模型错误里只提取固定的状态码, 不复制错误正文。凭据、聊天正文和
// 带签名的 URL 永远不进日志——与 interject.go 的 interjectionFailureReason
// 同一原则, 只是把工具链路的分类补全。
var (
	reAPIErrorCode = regexp.MustCompile(`错误码 (\d{1,10})`)
	reHTTPStatus   = regexp.MustCompile(`(?:HTTP|LLM API 返回) (\d{3})`)
)

// toolFailureReason 返回可安全写日志的失败分类。
// 只输出固定标签或纯数字状态码, 绝不输出 err.Error() 的原文。
func toolFailureReason(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errHistoryUnavailable):
		return "no_history_capability"
	}
	var perm permError
	if errors.As(err, &perm) {
		return "permission"
	}
	var noEvent noEventError
	if errors.As(err, &noEvent) {
		return "no_event"
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return "os_" + pathErr.Op
	}
	// 退出码不是敏感信息，而且它是区分"命令真的失败了"和"内部异常"的唯一线索：
	// B22 真机上 34 次失败全是兜底 error，看不出是不是非零退出。
	var exitCoder interface{ ExitCode() int }
	if errors.As(err, &exitCoder) {
		if code := exitCoder.ExitCode(); code > 0 {
			return "exit_" + strconv.Itoa(code)
		}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "network"
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return "bad_json"
	}
	text := err.Error()
	if m := reAPIErrorCode.FindStringSubmatch(text); len(m) == 2 {
		return "api_code_" + m[1]
	}
	if m := reHTTPStatus.FindStringSubmatch(text); len(m) == 2 {
		return "http_" + m[1]
	}
	return "error"
}

// toolTimingLine 组装一条失败日志。reason 已由 toolFailureReason 脱敏;
// 这里不接收 error 本身, 避免以后有人顺手把 err.Error() 拼进来。
func toolTimingLine(name string, elapsedMS int64, status, reason string) string {
	if reason == "" {
		return fmt.Sprintf("[ai] tool_timing name=%s elapsed_ms=%d status=%s", name, elapsedMS, status)
	}
	return fmt.Sprintf("[ai] tool_timing name=%s elapsed_ms=%d status=%s reason=%s", name, elapsedMS, status, reason)
}
