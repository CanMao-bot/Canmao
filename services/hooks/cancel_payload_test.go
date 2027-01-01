package hooks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gobot/services/subagent"
)

// digestRunner 只记录批次，供注入内容断言使用。
type digestRunner struct {
	mu      sync.Mutex
	batches []TurnRequest
}

func (d *digestRunner) RunHookTurn(_ context.Context, req TurnRequest) (string, error) {
	d.mu.Lock()
	d.batches = append(d.batches, req)
	d.mu.Unlock()
	return "ok", nil
}

func (d *digestRunner) snapshot() []TurnRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]TurnRequest(nil), d.batches...)
}

// cancelled 明确选择「不唤醒」：用户主动取消之后再跑一轮只是白烧额度。
// 但必须留一行日志，否则事后分不清“没唤醒”和“事件没收到”。
func TestCancelledTaskIsNotEnqueuedButLogged(t *testing.T) {
	var logs []string
	r := &digestRunner{}
	svc, st := newService(t, r, &fakeValidator{}, Config{Logf: func(format string, args ...interface{}) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}})

	svc.TaskCompleted(subagent.Task{
		ID:      "task-cancel",
		Status:  subagent.StatusCanceled,
		Scope:   subagent.Scope{Kind: "private", UserID: "u1"},
		ActorID: "u1",
		Hook:    &subagent.HookTarget{ParentSession: 1},
	})

	counts, err := st.Counts()
	if err != nil {
		t.Fatal(err)
	}
	for status, n := range counts {
		if n != 0 {
			t.Fatalf("取消的任务不得落库任何事件: %s=%d", status, n)
		}
	}
	if svc.Stats().Accepted != 0 {
		t.Fatalf("取消的任务不得计入已接受: %+v", svc.Stats())
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "task=task-cancel") || !strings.Contains(joined, "user_cancelled") {
		t.Fatalf("取消必须留一行可检索的日志:\n%s", joined)
	}
}

// 失败注入：带终态、错误类别、已完成什么；原始错误只留一行且过清洗，不许整段灌。
func TestFailedPayloadCarriesDigestWithoutRawError(t *testing.T) {
	r := &digestRunner{}
	svc, _ := newService(t, r, &fakeValidator{}, Config{})
	svc.SetSanitizer(func(s string) string {
		return strings.ReplaceAll(s, "sk-live-1234567890", "<REDACTED:sk:18>")
	})

	svc.TaskCompleted(subagent.Task{
		ID:        "task-fail",
		Status:    subagent.StatusFailed,
		Task:      "跑一遍完整构建",
		Summary:   "构建失败",
		ErrorKind: "HTTP 429 限流",
		Progress:  "已完成 2 轮、3 次工具调用（最近一步：run_command）",
		Error:     "模型调用失败: auth sk-live-1234567890\n第二行是请求体转储 SHOULD-NOT-APPEAR",
		Scope:     subagent.Scope{Kind: "private", UserID: "u1"},
		ActorID:   "u1",
		Hook:      &subagent.HookTarget{ParentSession: 1},
	})
	svc.tick(context.Background())

	batches := r.snapshot()
	if len(batches) != 1 || len(batches[0].Events) != 1 {
		t.Fatalf("失败事件应恰好跑一批: %+v", batches)
	}
	payload := batches[0].Events[0].Payload
	for _, want := range []string{
		"终态: 失败（failed）",
		"错误类别: HTTP 429 限流",
		"已完成: 已完成 2 轮、3 次工具调用",
		"摘要: 构建失败",
	} {
		if !strings.Contains(payload, want) {
			t.Fatalf("注入内容缺少 %q:\n%s", want, payload)
		}
	}
	if strings.Contains(payload, "sk-live-1234567890") {
		t.Fatalf("原始凭据进了注入内容:\n%s", payload)
	}
	if !strings.Contains(payload, "<REDACTED:sk:18>") {
		t.Fatalf("清洗标签应保留可诊断信息:\n%s", payload)
	}
	if strings.Contains(payload, "SHOULD-NOT-APPEAR") {
		t.Fatalf("原始错误文本整段灌进了注入内容:\n%s", payload)
	}
	if n := len([]rune(payload)); n > 2000 {
		t.Fatalf("注入内容没有封顶: %d 字", n)
	}
}

// 超时也走 failed 事件（主人本次的明确要求），标签写“超时”，不写 failed 枚举。
func TestTimeoutPayloadWakesWithTimeoutLabel(t *testing.T) {
	r := &digestRunner{}
	svc, _ := newService(t, r, &fakeValidator{}, Config{})
	svc.TaskCompleted(subagent.Task{
		ID:        "task-timeout",
		Status:    subagent.StatusTimeout,
		Task:      "跑一遍全量测试",
		Error:     "context deadline exceeded",
		ErrorKind: "超时（墙钟预算耗尽）",
		Hook:      &subagent.HookTarget{ParentSession: 1},
		Scope:     subagent.Scope{Kind: "private", UserID: "u1"},
	})
	svc.tick(context.Background())

	batches := r.snapshot()
	if len(batches) != 1 || len(batches[0].Events) != 1 {
		t.Fatalf("超时必须唤醒一轮: %+v", batches)
	}
	e := batches[0].Events[0]
	if e.Event != "failed" {
		t.Fatalf("超时事件名应为 failed: %q", e.Event)
	}
	if !strings.Contains(e.Payload, "终态: 超时（timeout）") {
		t.Fatalf("超时标签不对:\n%s", e.Payload)
	}
	if !strings.Contains(e.Payload, "超时（墙钟预算耗尽）") {
		t.Fatalf("错误类别没写进注入:\n%s", e.Payload)
	}
	if !strings.Contains(e.Payload, "无可复用的进展") {
		t.Fatalf("没有进展时必须如实写明，不能让父会话以为有产出:\n%s", e.Payload)
	}
}
