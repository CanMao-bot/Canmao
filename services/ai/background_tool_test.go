package ai

import (
	"context"
	"strings"
	"testing"
	"time"

	"gobot/core"
)

// bgRunContext 准备一个真实的本轮 run：自动后台化只在主会话里发生，
// 回投也需要会话 id 与作用域。
func bgRunContext(t *testing.T, s *Service) (context.Context, context.CancelFunc, int64) {
	t.Helper()
	ses, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	run, duplicate, err := s.session.BeginRun(ses.ID, "", "后台工具测试")
	if err != nil || duplicate {
		t.Fatalf("准备本轮 run 失败: duplicate=%v err=%v", duplicate, err)
	}
	ctx, cancel := context.WithCancel(core.WithEvent(context.Background(), securityEvent("1", "", "后台工具测试")))
	ctx = context.WithValue(ctx, runContextKey{}, run)
	return ctx, cancel, ses.ID
}

func addBackgroundableCommand(s *Service, timeout time.Duration, fn func(context.Context, map[string]interface{}) (string, error)) {
	tool := NewTool("run_command", "test", map[string]*ToolParam{
		"command": {Type: "string"},
	}, []string{"command"}, fn)
	tool.Risk = RiskHigh
	tool.Timeout = timeout
	s.AddTool(tool)
}

func waitBackgroundStatus(t *testing.T, s *Service, id, want string) backgroundToolTask {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		task, ok := s.backgroundTools().check(id)
		if ok && task.status == want {
			return task
		}
		if time.Now().After(deadline) {
			if !ok {
				t.Fatalf("后台任务 %s 不存在", id)
			}
			t.Fatalf("后台任务 %s 状态 = %s, want %s", id, task.status, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 超过阈值：立刻拿到句柄，结果稍后可查，并写回本轮会话历史。
func TestAutoBackgroundReturnsHandleThenInjectsResult(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = 1
	s.cfg.AI.ToolBackgroundMax = 2

	started, release := make(chan struct{}), make(chan struct{})
	addBackgroundableCommand(s, 0, func(ctx context.Context, _ map[string]interface{}) (string, error) {
		close(started)
		select {
		case <-release:
			return "bg-output-中文", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})

	ctx, cancel, sessionID := bgRunContext(t, s)
	defer cancel()

	returned := make(chan string, 1)
	go func() { returned <- s.executeTool(ctx, callFor("run_command", `{"command":"long-build"}`, "bg-call")) }()
	<-started

	var handle string
	select {
	case handle = <-returned:
	case <-time.After(8 * time.Second):
		t.Fatal("超过阈值后没有立即返回句柄")
	}
	id := taskIDFrom(handle)
	if id == "" || !strings.HasPrefix(id, "bg-") {
		t.Fatalf("句柄里没有后台 task_id: %q", handle)
	}
	if !strings.Contains(handle, "check_background_task") {
		t.Fatalf("句柄没有告诉模型如何查询: %q", handle)
	}
	if task, _ := s.backgroundTools().check(id); task.status != "running" {
		t.Fatalf("句柄返回时任务状态应为 running, got %s", task.status)
	}

	close(release)
	task := waitBackgroundStatus(t, s, id, "succeeded")
	if !strings.Contains(task.result, "bg-output-中文") {
		t.Fatalf("后台结果丢失: %q", task.result)
	}

	// 查询入口能取回结果。
	checked, err := s.checkBackgroundTaskCallback(context.Background(), map[string]interface{}{"task_id": id})
	if err != nil || !strings.Contains(checked, "bg-output-中文") || !strings.Contains(checked, "完成") {
		t.Fatalf("check_background_task 取不回结果: %q err=%v", checked, err)
	}

	// 结果必须注入会话历史（不许静默丢弃）。
	stored, err := s.session.Get(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Messages) == 0 {
		t.Fatal("会话历史为空")
	}
	last := stored.Messages[len(stored.Messages)-1]
	if last.Role != "system" || !strings.Contains(last.Content, backgroundResultMark) {
		t.Fatalf("后台结果没有以程序记录写回历史: %+v", last)
	}
	if !strings.Contains(last.Content, "bg-output-中文") || !strings.Contains(last.Content, id) {
		t.Fatalf("历史里的后台结果不完整: %q", last.Content)
	}
}

// 🔴 短命令行为不变：阈值内仍然同步返回，且不留下后台任务。
func TestShortCommandStaysSynchronous(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = 2

	addBackgroundableCommand(s, 0, func(context.Context, map[string]interface{}) (string, error) {
		time.Sleep(20 * time.Millisecond)
		return "quick-result", nil
	})
	ctx, cancel, _ := bgRunContext(t, s)
	defer cancel()

	out := s.executeTool(ctx, callFor("run_command", `{"command":"echo hi"}`, "short-call"))
	if out != "quick-result" {
		t.Fatalf("短命令应原样同步返回, got %q", out)
	}
	if strings.Contains(out, "task_id=") {
		t.Fatalf("短命令不应转后台: %q", out)
	}
	if tasks := s.backgroundTools().list(); len(tasks) != 0 {
		t.Fatalf("短命令不应留下后台任务: %+v", tasks)
	}
}

// 并发上限：槽位被占满时，后一条长命令继续同步等待，不会再起一个后台任务。
func TestBackgroundConcurrencyCapFallsBackToSync(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = 1
	s.cfg.AI.ToolBackgroundMax = 1

	startedOne, startedTwo := make(chan struct{}), make(chan struct{})
	releaseOne, releaseTwo := make(chan struct{}), make(chan struct{})
	addBackgroundableCommand(s, 0, func(ctx context.Context, args map[string]interface{}) (string, error) {
		switch strArg(args, "command") {
		case "one":
			close(startedOne)
			select {
			case <-releaseOne:
				return "one-done", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		default:
			close(startedTwo)
			select {
			case <-releaseTwo:
				return "two-done", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	})

	ctx, cancel, _ := bgRunContext(t, s)
	defer cancel()

	results := make(chan string, 2)
	go func() { results <- s.executeTool(ctx, callFor("run_command", `{"command":"one"}`, "cap-1")) }()
	<-startedOne

	var first string
	select {
	case first = <-results:
	case <-time.After(8 * time.Second):
		t.Fatal("第一条长命令没有转后台")
	}
	if taskIDFrom(first) == "" {
		t.Fatalf("第一条应拿到后台句柄: %q", first)
	}

	// 第二条在槽位已满时启动：超过阈值后必须仍卡在同步等待里。
	go func() { results <- s.executeTool(ctx, callFor("run_command", `{"command":"two"}`, "cap-2")) }()
	<-startedTwo
	select {
	case out := <-results:
		t.Fatalf("槽位满时第二条不应转后台，实际提前返回: %q", out)
	case <-time.After(1200 * time.Millisecond):
	}

	close(releaseOne)
	select {
	case out := <-results:
		t.Fatalf("第一条结束后、第二条工具本身未结束时不应返回: %q", out)
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseTwo)
	select {
	case out := <-results:
		if out != "two-done" {
			t.Fatalf("槽位满时应退回同步结果, got %q", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("第二条长命令没有返回")
	}
}

// 取消仍要立刻生效，后台任务终态为 canceled。
func TestBackgroundTaskCanceledByContext(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = 1

	started := make(chan struct{})
	addBackgroundableCommand(s, 0, func(ctx context.Context, _ map[string]interface{}) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})
	ctx, cancel, _ := bgRunContext(t, s)

	returned := make(chan string, 1)
	go func() {
		returned <- s.executeTool(ctx, callFor("run_command", `{"command":"cancel-me"}`, "cancel-call"))
	}()
	<-started

	var handle string
	select {
	case handle = <-returned:
	case <-time.After(8 * time.Second):
		t.Fatal("没有拿到后台句柄")
	}
	id := taskIDFrom(handle)
	cancel()

	task := waitBackgroundStatus(t, s, id, "canceled")
	if !strings.Contains(task.errText, "canceled") {
		t.Fatalf("取消终态缺少原因: %+v", task)
	}
	if snap, ok := s.backgroundTools().check(id); !ok || snap.status != "canceled" {
		t.Fatalf("取消后任务仍可查询且状态正确: %+v ok=%v", snap, ok)
	}
}

// 工具级超时的后台任务终态为 timeout。
func TestBackgroundTaskTimesOut(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = 1

	started := make(chan struct{})
	addBackgroundableCommand(s, 1500*time.Millisecond, func(ctx context.Context, _ map[string]interface{}) (string, error) {
		close(started)
		<-ctx.Done()
		return "partial", ctx.Err()
	})
	ctx, cancel, _ := bgRunContext(t, s)
	defer cancel()

	returned := make(chan string, 1)
	go func() { returned <- s.executeTool(ctx, callFor("run_command", `{"command":"slow"}`, "timeout-call")) }()
	<-started

	var handle string
	select {
	case handle = <-returned:
	case <-time.After(8 * time.Second):
		t.Fatal("没有拿到后台句柄")
	}
	task := waitBackgroundStatus(t, s, taskIDFrom(handle), "timeout")
	if task.status != "timeout" {
		t.Fatalf("超时终态 = %s", task.status)
	}
}

// 阈值配置与作用域：负数关闭；子代理里永远不转后台（它必须同步拿结果）。
func TestAutoBackgroundPolicy(t *testing.T) {
	s := securityFixture(t)
	s.cfg.AI.ToolBackgroundSeconds = -1
	if got := s.autoBackgroundSeconds(); got != 0 {
		t.Fatalf("负数应关闭自动后台, got %d", got)
	}
	s.cfg.AI.ToolBackgroundSeconds = 0
	if got := s.autoBackgroundSeconds(); got != defaultToolBackgroundSeconds {
		t.Fatalf("0 应回落默认 %d, got %d", defaultToolBackgroundSeconds, got)
	}
	s.cfg.AI.ToolBackgroundSeconds = 7
	if got := s.autoBackgroundSeconds(); got != 7 {
		t.Fatalf("显式阈值未生效: %d", got)
	}

	ctx, cancel, _ := bgRunContext(t, s)
	defer cancel()
	if !s.canAutoBackground(ctx, "run_command") {
		t.Fatal("主会话 + 白名单工具应允许自动后台")
	}
	if s.canAutoBackground(ctx, "write_file") {
		t.Fatal("非白名单工具不应自动后台")
	}
	subCtx := context.WithValue(ctx, subagentDepthKey{}, 1)
	if s.canAutoBackground(subCtx, "run_command") {
		t.Fatal("子代理必须同步拿结果，不能转后台")
	}
}
