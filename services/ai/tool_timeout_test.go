package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"gobot/core"
)

// fakeExit 模拟 *exec.ExitError 的 ExitCode() 形状。
type fakeExit struct{ code int }

func (f fakeExit) Error() string { return fmt.Sprintf("exit status %d", f.code) }
func (f fakeExit) ExitCode() int { return f.code }

// B22 ⑤：退出码不是敏感信息，而且它是区分"命令非零退出"和"内部异常"的唯一线索。
// 真机上 34 次失败全落兜底 error，分不清是哪种。
func TestToolFailureReasonReportsExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"exit 1", fakeExit{code: 1}, "exit_1"},
		{"exit 127", fmt.Errorf("wrap: %w", fakeExit{code: 127}), "exit_127"},
		{"exit 0 不算失败", fakeExit{code: 0}, "error"},
		{"命令超时归 timeout", fmt.Errorf("命令执行超时(30秒): %w", context.DeadlineExceeded), "timeout"},
		{"工具级超时归 timeout", context.DeadlineExceeded, "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolFailureReason(tc.err); got != tc.want {
				t.Fatalf("toolFailureReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// 工具级超时必须真的生效：Tool.Timeout 到点后回调被取消，不会一直挂着。
func TestToolLevelTimeoutCancelsCallback(t *testing.T) {
	s := securityFixture(t)
	slow := NewTool("slow_tool", "test", nil, nil, func(ctx context.Context, _ map[string]interface{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	slow.Risk = RiskLow
	slow.Timeout = 50 * time.Millisecond
	s.AddTool(slow)

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	// 回调只在 ctx 被取消时返回：没有工具级超时它就会一直挂着（测试自己会超时）。
	out := s.executeTool(ctx, callFor("slow_tool", `{}`, "slow"))
	if !strings.Contains(out, "中断") && !strings.Contains(out, "失败") && !strings.Contains(out, "取消") {
		t.Fatalf("超时结果缺少说明: %q", out)
	}
}
