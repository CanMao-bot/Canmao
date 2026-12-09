package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"testing"

	"gobot/core"
)

func TestToolFailureReasonIsFixedAndNeverLeaksErrorText(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"canceled", fmt.Errorf("wrap: %w", context.Canceled), "canceled"},
		{"history", fmt.Errorf("wrap: %w", errHistoryUnavailable), "no_history_capability"},
		{"permission", errNoPermission("仅主人"), "permission"},
		{"no_event", errNoEvent, "no_event"},
		{"path", &os.PathError{Op: "open", Path: `C:\secret\token.txt`, Err: os.ErrPermission}, "os_open"},
		{"network", &url.Error{Op: "Post", URL: "https://example.com/?token=SECRET", Err: errors.New("timeout")}, "network"},
		{"bad_json", &json.SyntaxError{Offset: 1}, "bad_json"},
		{"api_code", errors.New("QQ 接口 send_group_message 失败(错误码 40034127): no markdown"), "api_code_40034127"},
		{"http", errors.New("LLM API 返回 429: rate limited"), "http_429"},
		{"unknown", errors.New("token=SUPERSECRET https://user:pass@example.com/x"), "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolFailureReason(tc.err); got != tc.want {
				t.Fatalf("toolFailureReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestToolTimingFailureLogCarriesReasonWithoutSecrets(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	s := securityFixture(t)
	boom := NewTool("boom", "测试失败日志", nil, nil, func(context.Context, map[string]interface{}) (string, error) {
		return "", errors.New("token=SUPERSECRET https://user:pass@example.com/x")
	})
	boom.Risk = RiskLow
	s.AddTool(boom)

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	tc := ToolCall{ID: "call-boom"}
	tc.Function.Name = "boom"
	tc.Function.Arguments = `{}`
	out := s.executeTool(ctx, tc)
	if !strings.Contains(out, "工具执行失败") {
		t.Fatalf("工具失败应返回错误前缀: %q", out)
	}
	logged := buf.String()
	t.Logf("captured: %s", strings.TrimSpace(logged))
	if !strings.Contains(logged, "tool_timing name=boom") || !strings.Contains(logged, "status=failed") ||
		!strings.Contains(logged, "reason=error") {
		t.Fatalf("失败日志缺少固定原因: %s", logged)
	}
	if strings.Contains(logged, "SUPERSECRET") || strings.Contains(logged, "user:pass") {
		t.Fatalf("失败日志泄露了错误正文/凭据: %s", logged)
	}
}

func TestToolTimingFailureLogNamesMissingHistoryCapability(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	s := securityFixture(t)
	missing := NewTool("history_probe", "测试能力缺失分类", nil, nil, func(context.Context, map[string]interface{}) (string, error) {
		return "", errHistoryUnavailable
	})
	missing.Risk = RiskLow
	s.AddTool(missing)

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	tc := ToolCall{ID: "call-history"}
	tc.Function.Name = "history_probe"
	tc.Function.Arguments = `{}`
	s.executeTool(ctx, tc)
	t.Logf("captured: %s", strings.TrimSpace(buf.String()))
	if !strings.Contains(buf.String(), "reason=no_history_capability") {
		t.Fatalf("能力缺失应打出可定位的分类: %s", buf.String())
	}
}
