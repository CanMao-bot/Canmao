package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/hooks"
	hookstore "gobot/store/hooks"
	"gobot/store/usage"
)

// newTestHookService 把真实的 store/hooks 挂到 AI 服务上。测试用 RunOnce
// 显式驱动一轮（与常驻循环同一个 tick），不靠墙钟轮询——testpolicy 禁止
// “Sleep + 截止时间”式断言。
func newTestHookService(t *testing.T, s *Service, cfg hooks.Config) *hooks.Service {
	t.Helper()
	st, err := hookstore.New(t.TempDir(), hookstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MergeWindow == 0 {
		cfg.MergeWindow = time.Millisecond
	}
	svc := hooks.New(st, s, nil, cfg)
	s.SetHookService(svc)
	t.Cleanup(func() { st.Close() })
	return svc
}

func usageRowsByKey(t *testing.T, st *usage.Store) map[string]usage.Aggregate {
	t.Helper()
	rows, err := st.Query(context.Background(), 0, time.Now().Add(time.Hour).Unix(), usage.ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]usage.Aggregate{}
	for _, r := range rows {
		out[r.Key] = r
	}
	return out
}

// 后台命令完成 → 走 store/hooks 注入父会话并**自动跑一轮**，
// 这一轮的模型调用记在 aux:bgtool，注入内容是“命令+退出码+摘要”。
func TestBackgroundCompletionRunsHookTurnTaggedBGTool(t *testing.T) {
	s := securityFixture(t)
	usageStore := attachTestUsage(t, s)
	s.cfg.AI.ToolBackgroundSeconds = 1
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "后台构建已完成，我接着处理")
	})
	hs := newTestHookService(t, s, hooks.Config{})

	started, release := make(chan struct{}), make(chan struct{})
	addBackgroundableCommand(s, 0, func(context.Context, map[string]interface{}) (string, error) {
		close(started)
		<-release
		return strings.Repeat("构建日志行\n", 300) + "BUILD-OK", nil
	})
	ctx, cancel, sessionID := bgRunContext(t, s)
	defer cancel()

	returned := make(chan string, 1)
	go func() {
		returned <- s.executeTool(ctx, callFor("run_command", `{"command":"go build ./..."}`, "bg-hook"))
	}()
	<-started
	var handle string
	select {
	case handle = <-returned:
	case <-time.After(20 * time.Second):
		t.Fatal("没有拿到后台句柄")
	}
	id := taskIDFrom(handle)
	close(release)
	waitBackgroundStatus(t, s, id, "succeeded")

	// 完成事件已落库；驱动一轮合并派发。
	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("一次后台完成只能跑一轮, calls=%d", calls.Load())
	}

	se, err := s.session.Get(sessionID)
	if err != nil || se == nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	if len(se.Messages) == 0 {
		t.Fatal("会话历史为空")
	}
	if last := se.Messages[len(se.Messages)-1]; last.Role != "assistant" || !strings.Contains(last.Content, "后台构建已完成") {
		t.Fatalf("注入后的一轮回复没有落进父会话: %+v", last)
	}
	injected := ""
	for _, m := range se.Messages {
		if m.Role == "system" && strings.Contains(m.Content, backgroundResultMark) {
			injected = m.Content
		}
	}
	if injected == "" {
		t.Fatal("后台结果没有以程序记录写回历史")
	}
	for _, want := range []string{"命令: go build ./...", "退出码: 0", "输出摘要:", "中间省略", "BUILD-OK"} {
		if !strings.Contains(injected, want) {
			t.Fatalf("注入内容缺少 %q:\n%s", want, injected)
		}
	}
	if n := strings.Count(injected, "构建日志行"); n > 40 {
		t.Fatalf("整段原始输出被灌进了上下文: %d 行", n)
	}
	if n := len([]rune(injected)); n > 3000 {
		t.Fatalf("注入内容没有封顶: %d 字", n)
	}
	if stats := hs.Stats(); stats.Rounds != 1 || stats.Fired != 1 {
		t.Fatalf("一事件应只跑一轮: %+v", stats)
	}

	s.CloseUsage()
	rows := usageRowsByKey(t, usageStore)
	bg, ok := rows[core.UsageCategoryAux+"bgtool"]
	if !ok || bg.Calls != 1 {
		t.Fatalf("后台工具那一轮没有记到 aux:bgtool: %+v", rows)
	}
	if hook, ok := rows[core.UsageCategoryAux+"hook"]; ok && hook.Calls > 0 {
		t.Fatalf("aux:bgtool 被记成了 aux:hook: %+v", rows)
	}
	// /usage 用同一份聚合渲染：aux:bgtool 必须独立成行。
	var cats []usage.Aggregate
	for _, r := range rows {
		cats = append(cats, r)
	}
	if text := renderUsage(1, nil, nil, nil, cats, nil, 0, 0); !strings.Contains(text, "aux:bgtool：调用 1 次") {
		t.Fatalf("/usage 里看不到独立的 aux:bgtool 计数:\n%s", text)
	}
}

// 🔴 防风暴：5 条后台命令同时完成 → 只跑 1 轮（靠 B19 的合并窗口，不是新逻辑）。
func TestFiveBackgroundCompletionsMergeIntoOneTurn(t *testing.T) {
	s := securityFixture(t)
	usageStore := attachTestUsage(t, s)
	s.cfg.AI.ToolBackgroundSeconds = 1
	s.cfg.AI.ToolBackgroundMax = 8
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "五条后台结果合并后只处理一次")
	})
	hs := newTestHookService(t, s, hooks.Config{MaxBatch: 10})

	var seq atomic.Int32
	started := make(chan struct{}, 5)
	release := make(chan struct{})
	addBackgroundableCommand(s, 0, func(context.Context, map[string]interface{}) (string, error) {
		n := seq.Add(1)
		started <- struct{}{}
		<-release
		return fmt.Sprintf("OUT-%d", n), nil
	})
	ctx, cancel, _ := bgRunContext(t, s)
	defer cancel()

	handles := make(chan string, 5)
	for i := 0; i < 5; i++ {
		go func(n int) {
			handles <- s.executeTool(ctx, callFor("run_command", fmt.Sprintf(`{"command":"job-%d"}`, n), fmt.Sprintf("bg-storm-%d", n)))
		}(i)
	}
	for i := 0; i < 5; i++ {
		select {
		case <-started:
		case <-time.After(20 * time.Second):
			t.Fatal("第 " + fmt.Sprint(i+1) + " 条后台命令没有启动")
		}
	}
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		select {
		case handle := <-handles:
			id := taskIDFrom(handle)
			if id == "" {
				t.Fatalf("句柄缺少 task_id: %q", handle)
			}
			ids = append(ids, id)
		case <-time.After(20 * time.Second):
			t.Fatal("没有拿到全部后台句柄")
		}
	}
	close(release)
	for _, id := range ids {
		waitBackgroundStatus(t, s, id, "succeeded")
	}

	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("5 条后台完成必须只跑 1 轮, calls=%d", calls.Load())
	}
	stats := hs.Stats()
	if stats.Rounds != 1 || stats.Fired != 5 {
		t.Fatalf("合并语义不对: rounds=%d fired=%d", stats.Rounds, stats.Fired)
	}

	s.CloseUsage()
	rows := usageRowsByKey(t, usageStore)
	if bg, ok := rows[core.UsageCategoryAux+"bgtool"]; !ok || bg.Calls != 1 {
		t.Fatalf("合并后的那一轮应只记 1 次 aux:bgtool: %+v", rows)
	}
}

// 未声明 announce 的群：注入并跑一轮，但消息一条都不发（沿用 B19 的工具过滤）。
func TestBackgroundHookRunsSilentlyInGroupWithoutAnnounce(t *testing.T) {
	s := securityFixture(t)
	enableTestGroupAI(t, s, "G")
	s.cfg.AI.ToolBackgroundSeconds = 1
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "群里不该看到这句")
	})
	hs := newTestHookService(t, s, hooks.Config{})

	started, release := make(chan struct{}), make(chan struct{})
	addBackgroundableCommand(s, 0, func(context.Context, map[string]interface{}) (string, error) {
		close(started)
		<-release
		return "GROUP-OUT", nil
	})
	se, err := s.session.GetCurrent("group", "G", "", "")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := s.session.BeginRun(se.ID, "", "群里跑个长命令")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(core.WithEvent(context.Background(), securityEvent("1", "G", "群里跑个长命令")), runContextKey{}, run)
	defer drainSent(s)

	returned := make(chan string, 1)
	go func() {
		returned <- s.executeTool(ctx, callFor("run_command", `{"command":"long-job"}`, "bg-group"))
	}()
	<-started
	var handle string
	select {
	case handle = <-returned:
	case <-time.After(20 * time.Second):
		t.Fatal("没有拿到后台句柄")
	}
	close(release)
	waitBackgroundStatus(t, s, taskIDFrom(handle), "succeeded")

	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("群里未 announce 仍要跑一轮, calls=%d", calls.Load())
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("未 announce 的群不得因后台工具完成而发言: %v", got)
	}
	if stats := hs.Stats(); stats.Fired != 1 {
		t.Fatalf("事件应正常终结而不是被丢弃: %+v", stats)
	}
	fresh, err := s.session.Get(se.ID)
	if err != nil || fresh == nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	found := false
	for _, m := range fresh.Messages {
		if m.Role == "assistant" && strings.Contains(m.Content, "群里不该看到这句") {
			found = true
		}
	}
	if !found {
		t.Fatal("静默轮次也必须跑完并把回复留在父会话历史里")
	}
}

// 崩溃恢复：重启后遗留的“运行中”后台步骤必须被判定失败并留痕，不许永远挂着。
func TestRecoverBackgroundToolsMarksOrphansFailed(t *testing.T) {
	s := securityFixture(t)
	se, err := s.session.GetCurrent("private", "", "3", "")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := s.session.BeginRun(se.ID, "", "后台工具重启恢复")
	if err != nil {
		t.Fatal(err)
	}
	orphan, _, err := s.session.BeginStep(run.ID, "call-orphan", "run_command", `{"command":"long-job"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.UpdateStep(orphan.ID, "background", "已转入后台执行"); err != nil {
		t.Fatal(err)
	}
	done, _, err := s.session.BeginStep(run.ID, "call-done", "run_command", `{"command":"quick"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.UpdateStep(done.ID, "succeeded", "ok"); err != nil {
		t.Fatal(err)
	}

	s.RecoverBackgroundTools()

	steps, err := s.session.Steps(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var orphanStep, doneStep sessionStep
	for _, st := range steps {
		switch st.Name {
		case "run_command":
			if strings.Contains(st.Args, "long-job") {
				orphanStep = sessionStep{status: st.Status, result: st.Result}
			} else {
				doneStep = sessionStep{status: st.Status, result: st.Result}
			}
		}
	}
	if orphanStep.status != "failed" {
		t.Fatalf("遗留后台步骤应判失败, got %q", orphanStep.status)
	}
	for _, want := range []string{"进程重启", "结果未知"} {
		if !strings.Contains(orphanStep.result, want) {
			t.Fatalf("恢复留痕缺少 %q: %q", want, orphanStep.result)
		}
	}
	if doneStep.status != "succeeded" || doneStep.result != "ok" {
		t.Fatalf("已完成的步骤不得被恢复逻辑改写: %+v", doneStep)
	}
}

type sessionStep struct {
	status string
	result string
}

// 注入里的“退出码”必须来自子进程，取不到就说未知；摘要要头尾各留一段。
func TestBackgroundExitCodeAndOutputSummary(t *testing.T) {
	if got := backgroundExitCode(toolExecOutcome{}); got != "0" {
		t.Fatalf("成功应为 0, got %q", got)
	}
	if got := backgroundExitCode(toolExecOutcome{err: errors.New("exit status 2")}); got != "2" {
		t.Fatalf("退出码没从 exec.ExitError 里取出来: %q", got)
	}
	if got := backgroundExitCode(toolExecOutcome{err: context.DeadlineExceeded}); got != "" {
		t.Fatalf("超时没有退出码，不得猜 0: %q", got)
	}
	if exitLabel("") != "未知" {
		t.Fatal("空退出码应显示未知")
	}

	lines := []string{"line-1", "line-2", "line-3", "line-4", "line-5", "line-6"}
	summary := summarizeBackgroundOutput(strings.Join(lines, "\n"), 2, 2, 100, 100)
	for _, want := range []string{"line-1", "line-2", "line-5", "line-6", "中间省略 2 行"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("摘要缺少 %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "line-3") || strings.Contains(summary, "line-4") {
		t.Fatalf("摘要没有省略中间部分:\n%s", summary)
	}
	// 短输出原样保留，不做无意义的省略。
	if got := summarizeBackgroundOutput("short", 2, 2, 100, 100); got != "short" {
		t.Fatalf("短输出被改写: %q", got)
	}
}
