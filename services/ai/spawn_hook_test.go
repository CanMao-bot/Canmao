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
	"gobot/services/subagent"
	"gobot/store/usage"
)

// spawnRunContext 准备"派活的那一轮"：spawn 只能唤醒发起者当前会话，所以
// 上下文里必须有本轮 run 的会话 id。
func spawnRunContext(t *testing.T, s *Service, scope, gid, uid, text string) (context.Context, context.CancelFunc, int64) {
	t.Helper()
	ses, err := s.session.GetCurrent(scope, gid, uid, "")
	if err != nil {
		t.Fatal(err)
	}
	run, duplicate, err := s.session.BeginRun(ses.ID, "", text)
	if err != nil || duplicate {
		t.Fatalf("准备本轮 run 失败: duplicate=%v err=%v", duplicate, err)
	}
	ctx, cancel := context.WithCancel(core.WithEvent(context.Background(), securityEvent(uid, gid, text)))
	ctx = context.WithValue(ctx, runContextKey{}, run)
	return ctx, cancel, ses.ID
}

// waitSubagent 等任务终态。Wait 返回时 recordResult 已经跑完（含 sink 投递），
// 所以不需要墙钟轮询。
func waitSubagent(t *testing.T, mgr *subagent.Manager, id string) subagent.Task {
	t.Helper()
	done, ok := mgr.Wait(context.Background(), id, 20*time.Second)
	if !ok {
		t.Fatalf("子代理任务 %s 未在预期时间内结束", id)
	}
	return done
}

func hookNotices(t *testing.T, s *Service, sessionID int64) []string {
	t.Helper()
	se, err := s.session.Get(sessionID)
	if err != nil || se == nil {
		t.Fatalf("读取会话失败: %v", err)
	}
	var out []string
	for _, m := range se.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "[后台任务钩子]") {
			out = append(out, m.Content)
		}
	}
	return out
}

// 🔴 B24c 主线：background=true 的 spawn 绑钩子；终态唤醒父会话跑**一轮**，
// 并且整条链路上只有一次对外输出（钩子那一轮），不再叠加 B13 的回投推送。
func TestBackgroundSpawnWakesParentExactlyOnce(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)
	usageStore := attachTestUsage(t, s)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "子代理结论：目录已清理")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	ctx, cancel, sessionID := spawnRunContext(t, s, "private", "", "1", "清理临时目录")
	defer cancel()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "清理临时目录并报告",
		"background": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := taskIDFrom(out)
	if id == "" {
		t.Fatalf("没有 task_id: %s", out)
	}
	done := waitSubagent(t, s.subagents, id)
	if done.Status != subagent.StatusSucceeded {
		t.Fatalf("子代理应成功: %+v", done)
	}
	if done.Hook == nil || done.Hook.ParentSession != sessionID {
		t.Fatalf("spawn 没有把钩子绑到发起者会话: %+v", done.Hook)
	}

	hs.RunOnce(context.Background())
	if got := calls.Load(); got != 2 {
		t.Fatalf("一次子代理完成应只多跑一轮（子代理 1 次 + 钩子 1 次），实际 %d 次模型调用", got)
	}
	if stats := hs.Stats(); stats.Rounds != 1 || stats.Fired != 1 {
		t.Fatalf("终态应恰好触发一轮: %+v", stats)
	}
	// 私聊：钩子轮自己会回复一次。若 B13 的回投还在，用户会收到两条。
	if sent := drainSent(s); len(sent) != 1 {
		t.Fatalf("同一终态只允许一次对外输出, 实际发了 %d 条: %v", len(sent), sent)
	}
	notices := hookNotices(t, s, sessionID)
	if len(notices) != 1 || !strings.Contains(notices[0], "终态: 成功（succeeded）") {
		t.Fatalf("钩子注入内容不对: %+v", notices)
	}
	if !strings.Contains(notices[0], "task_id="+id) {
		t.Fatalf("注入内容缺 task_id:\n%s", notices[0])
	}

	s.CloseUsage()
	rows := usageRowsByKey(t, usageStore)
	if hook, ok := rows[core.UsageCategoryAux+"hook"]; !ok || hook.Calls != 1 {
		t.Fatalf("钩子轮没有记到 aux:hook: %+v", rows)
	}
	if _, ok := rows[core.UsageCategoryAux+"bgtool"]; ok {
		t.Fatalf("spawn 的钩子轮被记成了 aux:bgtool: %+v", rows)
	}
	if sub, ok := rows[core.UsageCategorySubagent]; !ok || sub.Calls != 1 {
		t.Fatalf("子代理本身的调用应继续记 subagent 桶: %+v", rows)
	}
	// /usage 用同一份聚合渲染：aux:hook 必须独立成行，不能和 subagent 混在一起。
	var cats []usage.Aggregate
	for _, r := range rows {
		cats = append(cats, r)
	}
	if text := renderUsage(1, nil, nil, nil, cats, nil, 0, 0); !strings.Contains(text, "aux:hook：调用 1 次") {
		t.Fatalf("/usage 里看不到独立的 aux:hook 计数:\n%s", text)
	}
}

// 🔴 B24c ③-b：background=false 且在前台窗口内完成 → 主 agent 本来就在跑，
// 不许再额外触发一轮（一次任务花两份钱、还可能自问自答）。
func TestForegroundSpawnInWindowRunsNoExtraTurn(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)
	usageStore := attachTestUsage(t, s)
	s.foregroundWait = 10 * time.Second
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "前台子代理结论：磁盘够用")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	ctx, cancel, _ := spawnRunContext(t, s, "private", "", "1", "看看磁盘")
	defer cancel()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "查看剩余磁盘空间",
		"background": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "前台子代理结论") {
		t.Fatalf("前台窗口内应直接拿到结果: %s", out)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("前台完成不许再跑一轮, 模型调用 %d 次", got)
	}
	hs.RunOnce(context.Background())
	if stats := hs.Stats(); stats.Rounds != 0 || stats.Fired != 0 {
		t.Fatalf("前台窗口内完成不应产生钩子事件: %+v", stats)
	}
	if sent := drainSent(s); len(sent) != 0 {
		t.Fatalf("前台完成不该再推消息: %v", sent)
	}
	s.CloseUsage()
	if rows := usageRowsByKey(t, usageStore); rows[core.UsageCategoryAux+"hook"].Calls != 0 {
		t.Fatalf("前台窗口内完成不应有 aux:hook 调用: %+v", rows)
	}
}

// 🔴 B24c ③-c：background=false 但前台超时转后台 → 从转后台起补绑钩子，
// 终态唤醒父会话。
func TestForegroundTimeoutConvertsToHookTurn(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)
	usageStore := attachTestUsage(t, s)
	s.foregroundWait = 30 * time.Millisecond
	// 子代理的模型调用刻意慢 400ms：30ms 的前台窗口一定等不到它，从而走
	// “转后台”这条分支；400ms 又远小于任何请求超时。
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		completeText(w, "超时转后台后终于跑完了")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	ctx, cancel, sessionID := spawnRunContext(t, s, "private", "", "1", "跑一遍全量测试")
	defer cancel()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "跑一遍全量测试并报告失败",
		"background": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "已自动转为后台执行") {
		t.Fatalf("前台窗口到期应转后台: %s", out)
	}
	id := taskIDFrom(out)
	done := waitSubagent(t, s.subagents, id)
	if done.Hook == nil || done.Hook.ParentSession != sessionID {
		t.Fatalf("转后台时没有补绑钩子: %+v", done.Hook)
	}

	hs.RunOnce(context.Background())
	if stats := hs.Stats(); stats.Rounds != 1 {
		t.Fatalf("转后台后的终态必须唤醒一轮: %+v", stats)
	}
	if sent := drainSent(s); len(sent) != 1 {
		t.Fatalf("转后台后也只允许一次对外输出, 实际 %d 条: %v", len(sent), sent)
	}
	s.CloseUsage()
	if rows := usageRowsByKey(t, usageStore); rows[core.UsageCategoryAux+"hook"].Calls != 1 {
		t.Fatalf("转后台那一轮应记 aux:hook: %+v", rows)
	}
}

// failingSecretRunner 是"注定失败"的执行器：错误里故意带一个凭据和一段
// 请求体，用来验证注入内容既带失败摘要、又不把原始文本灌进去。
type failingSecretRunner struct{ attempts atomic.Int32 }

func (r *failingSecretRunner) Run(context.Context, subagent.RunRequest) (subagent.RunResult, error) {
	r.attempts.Add(1)
	return subagent.RunResult{
		ErrorKind: "执行错误",
		Progress:  "已完成 1 轮、0 次工具调用",
	}, errors.New("auth failed: Bearer sk-live-abcdef1234567890\n" +
		"body: full request dump SHOULD-NOT-APPEAR")
}

func startHookTestManager(t *testing.T, hs *hooks.Service, runner subagent.Runner) *subagent.Manager {
	t.Helper()
	mgr := subagent.New(subagent.Config{})
	mgr.SetRunner(runner)
	mgr.SetCompletionSink(hs)
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
		cancel()
	})
	return mgr
}

// 🔴 主人本次的明确要求：失败必须唤醒父会话，注入内容带失败摘要（终态、
// 错误类别、已完成什么），且不把原始错误文本/凭据灌进去。
func TestFailedSubagentWakesParentWithDigest(t *testing.T) {
	s := securityFixture(t)
	usageStore := attachTestUsage(t, s)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "收到失败摘要，我重派一个子代理")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	se, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	runner := &failingSecretRunner{}
	mgr := startHookTestManager(t, hs, runner)
	task, err := mgr.Spawn(subagent.Spec{
		Task:    "跑一条必然非零退出的命令",
		Scope:   subagent.Scope{Kind: "private", UserID: "1"},
		ActorID: "1",
		Notify:  true,
		Hook:    &subagent.HookTarget{ParentSession: se.ID},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := waitSubagent(t, mgr, task.ID)
	if done.Status != subagent.StatusFailed {
		t.Fatalf("任务应失败: %+v", done)
	}

	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("失败终态必须唤醒父会话跑一轮, 模型调用 %d 次", calls.Load())
	}
	if stats := hs.Stats(); stats.Fired != 1 {
		t.Fatalf("失败事件应被消费: %+v", stats)
	}
	notices := hookNotices(t, s, se.ID)
	if len(notices) != 1 {
		t.Fatalf("应有且只有一条失败注入: %d", len(notices))
	}
	notice := notices[0]
	for _, want := range []string{
		"event=failed",
		"终态: 失败（failed）",
		"错误类别: 执行错误",
		"已完成: 已完成 1 轮、0 次工具调用",
	} {
		if !strings.Contains(notice, want) {
			t.Fatalf("失败注入缺少 %q:\n%s", want, notice)
		}
	}
	if strings.Contains(notice, "sk-live-abcdef1234567890") {
		t.Fatalf("原始凭据进了父会话历史:\n%s", notice)
	}
	if !strings.Contains(notice, "<REDACTED:bearer:") {
		t.Fatalf("B22 清洗标签应留下来:\n%s", notice)
	}
	if strings.Contains(notice, "SHOULD-NOT-APPEAR") {
		t.Fatalf("原始错误文本整段灌进了注入内容:\n%s", notice)
	}
	if sent := drainSent(s); len(sent) != 1 {
		t.Fatalf("失败终态也只允许一次对外输出, 实际 %d 条", len(sent))
	}
	s.CloseUsage()
	rows := usageRowsByKey(t, usageStore)
	if hook, ok := rows[core.UsageCategoryAux+"hook"]; !ok || hook.Calls != 1 {
		t.Fatalf("失败唤醒那一轮应记 aux:hook: %+v", rows)
	}
}

// 超时同样必须唤醒（失败/超时都映射到 failed）。
func TestTimeoutSubagentWakesParent(t *testing.T) {
	s := securityFixture(t)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "子代理超时了，我改成分批跑")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	se, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	mgr := startHookTestManager(t, hs, blockingRunner{})
	task, err := mgr.Spawn(subagent.Spec{
		Task:    "跑到超时为止",
		Scope:   subagent.Scope{Kind: "private", UserID: "1"},
		ActorID: "1",
		Timeout: 20 * time.Millisecond,
		Notify:  true,
		Hook:    &subagent.HookTarget{ParentSession: se.ID},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := waitSubagent(t, mgr, task.ID)
	if done.Status != subagent.StatusTimeout {
		t.Fatalf("任务应超时: %+v", done)
	}
	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("超时必须唤醒父会话, 模型调用 %d 次", calls.Load())
	}
	notices := hookNotices(t, s, se.ID)
	if len(notices) != 1 || !strings.Contains(notices[0], "终态: 超时（timeout）") {
		t.Fatalf("超时注入内容不对: %+v", notices)
	}
}

type blockingRunner struct{}

func (blockingRunner) Run(ctx context.Context, _ subagent.RunRequest) (subagent.RunResult, error) {
	<-ctx.Done()
	return subagent.RunResult{Progress: "已完成 0 轮"}, ctx.Err()
}

// 真实执行器（subagentRunner）的超时：错误类别由 subagentErrorKind 归出来，
// 已完成什么由 runSubagentLoop 的 Progress 带出来——这两处必须端到端验一次，
// 否则钩子正文里的“错误类别/已完成”就只是 fake 自己填的值。
func TestSubagentTimeoutCarriesKindAndProgress(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		// 第一次是子代理自己的模型调用：拖到任务 timeout 之后。
		if calls.Add(1) == 1 {
			time.Sleep(1500 * time.Millisecond)
		}
		completeText(w, "子代理超时了，我改成分批跑")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	ctx, cancel, sessionID := spawnRunContext(t, s, "private", "", "1", "跑个会超时的任务")
	defer cancel()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":        "跑一遍全量测试并报告失败",
		"background":  true,
		"timeout_sec": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitSubagent(t, s.subagents, taskIDFrom(out))
	if done.Status != subagent.StatusTimeout {
		t.Fatalf("任务应超时: %+v", done)
	}
	if done.ErrorKind == "" {
		t.Fatal("超时任务的失败类别没有带出来")
	}

	hs.RunOnce(context.Background())
	notices := hookNotices(t, s, sessionID)
	if len(notices) != 1 {
		t.Fatalf("超时必须唤醒一轮: %d", len(notices))
	}
	notice := notices[0]
	if !strings.Contains(notice, "终态: 超时（timeout）") {
		t.Fatalf("注入里的终态不对:\n%s", notice)
	}
	if !strings.Contains(notice, "错误类别: 超时（墙钟预算耗尽）") {
		t.Fatalf("失败类别没有端到端带出来:\n%s", notice)
	}
	if !strings.Contains(notice, "已完成: 已完成 0 轮") {
		t.Fatalf("“已完成什么”没有端到端带出来:\n%s", notice)
	}
}

// 失败类别只产出标签，不产出一份新的错误分类体系。
func TestSubagentErrorKindClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"timeout", context.DeadlineExceeded, "超时（墙钟预算耗尽）"},
		{"cancel", context.Canceled, "已取消（调用方中断）"},
		{"permanent", fmt.Errorf("%w: 本群 AI 已关闭", hooks.ErrPermanent), "被拒绝（权限或策略）"},
		{"model-429", &subagentModelFailure{Class: "http_429", Err: errors.New("429")}, "HTTP 429 限流"},
		{"other", errors.New("boom"), "执行错误"},
		{"nil", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := subagentErrorKind(tc.err); got != tc.want {
				t.Fatalf("类别 = %q, want %q", got, tc.want)
			}
		})
	}
}

// 🔴 防风暴沿用 B19：5 个子代理同时失败 → 合并窗口内只跑 1 轮。
func TestFiveFailedSubagentsMergeIntoOneTurn(t *testing.T) {
	s := securityFixture(t)
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "五个失败合并后只处理一次")
	})
	hs := newTestHookService(t, s, hooks.Config{MaxBatch: 10, MergeWindow: time.Millisecond})
	defer drainSent(s)

	se, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	mgr := startHookTestManager(t, hs, &failingSecretRunner{})
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		task, err := mgr.Spawn(subagent.Spec{
			Task:    fmt.Sprintf("注定失败的任务-%d", i),
			Scope:   subagent.Scope{Kind: "private", UserID: "1"},
			ActorID: "1",
			Notify:  true,
			Hook:    &subagent.HookTarget{ParentSession: se.ID},
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	for _, id := range ids {
		if done := waitSubagent(t, mgr, id); done.Status != subagent.StatusFailed {
			t.Fatalf("任务 %s 应失败: %+v", id, done)
		}
	}

	hs.RunOnce(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("5 个失败必须合并成 1 轮, 模型调用 %d 次", calls.Load())
	}
	stats := hs.Stats()
	if stats.Rounds != 1 || stats.Fired != 5 {
		t.Fatalf("合并语义不对: rounds=%d fired=%d", stats.Rounds, stats.Fired)
	}
	if sent := drainSent(s); len(sent) != 1 {
		t.Fatalf("合并后仍只允许一次对外输出, 实际 %d 条", len(sent))
	}
}

// 未 announce 的群：注入并跑一轮，但一条消息都不发（B19 的工具过滤）。
func TestSpawnHookStaysSilentInUnannouncedGroup(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)
	enableTestGroupAI(t, s, "G")
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completeText(w, "群里不该看到这句")
	})
	hs := newTestHookService(t, s, hooks.Config{})
	defer drainSent(s)

	ctx, cancel, sessionID := spawnRunContext(t, s, "group", "G", "1", "群里派个活")
	defer cancel()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "群里跑个内部任务",
		"background": true,
		"announce":   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitSubagent(t, s.subagents, taskIDFrom(out))
	if done.Hook == nil || done.Hook.Announce {
		t.Fatalf("announce=false 必须原样传下去: %+v", done.Hook)
	}
	hs.RunOnce(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("群里未 announce 仍要注入并跑一轮, 模型调用 %d 次", calls.Load())
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("未 announce 的群不得因子代理完成而发言: %v", got)
	}
	if stats := hs.Stats(); stats.Fired != 1 {
		t.Fatalf("事件应正常终结而不是被丢弃: %+v", stats)
	}
	notices := hookNotices(t, s, sessionID)
	if len(notices) != 1 {
		t.Fatalf("静默轮的注入也必须落进父会话历史: %d", len(notices))
	}
}

// 子代理不能再派子代理，也不许越代绑钩子：depth>0 时根本不绑。
func TestNestedSpawnDoesNotBindHook(t *testing.T) {
	s := securityFixture(t)
	ctx, cancel, _ := spawnRunContext(t, s, "private", "", "1", "嵌套派活")
	defer cancel()
	ctx = context.WithValue(ctx, subagentDepthKey{}, 1)
	if h := s.subagentHookTarget(ctx, 1, "private", "", "1", true); h != nil {
		t.Fatalf("子代理自设的父会话钩子必须不绑: %+v", h)
	}
	// 顶层才绑，并且指向本轮会话。
	se, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.subagentHookTarget(ctx, 0, "private", "", "1", true)
	if h == nil || h.ParentSession != se.ID {
		t.Fatalf("顶层 spawn 应绑到发起者会话: %+v", h)
	}
}

// 群标识对不上时不绑钩子：宁可退回回投，也不把事件写到别的群。
func TestHookTargetRejectsMismatchedGroup(t *testing.T) {
	s := securityFixture(t)
	ctx, cancel, _ := spawnRunContext(t, s, "group", "G", "1", "跨群派活")
	defer cancel()
	if h := s.subagentHookTarget(ctx, 0, "group", "OTHER", "1", true); h != nil {
		t.Fatalf("群标识不匹配不得绑钩子: %+v", h)
	}
}
