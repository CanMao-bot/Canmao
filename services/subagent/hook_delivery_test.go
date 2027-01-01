package subagent

import (
	"context"
	"sync"
	"testing"
	"time"
)

// countingSink 统计收到的终态事件。钩子链在 ai 层，这里只验证“Manager 是否把
// 终态交给 sink”以及“交给 sink 之后是否还会再回投一次”。
type countingSink struct {
	mu    sync.Mutex
	tasks []Task
}

func (s *countingSink) TaskCompleted(t Task) {
	s.mu.Lock()
	s.tasks = append(s.tasks, t)
	s.mu.Unlock()
}

func (s *countingSink) snapshot() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Task(nil), s.tasks...)
}

func hookTarget(parent int64) *HookTarget { return &HookTarget{ParentSession: parent} }

// 🔴 B24c ②：绑了钩子的任务不许再单独回投——同一个终态只能产生一次对外输出。
func TestHookBoundTaskIsHandedToSinkInsteadOfDeliver(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)
	sink := &countingSink{}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{
		Task:   "绑了钩子的后台任务",
		Scope:  Scope{Kind: "private", UserID: "u1"},
		Notify: true,
		Hook:   hookTarget(42),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
	if got := sink.snapshot(); len(got) != 1 || got[0].ID != task.ID {
		t.Fatalf("终态应恰好交给 sink 一次: %+v", got)
	}
	if n := d.count(); n != 0 {
		t.Fatalf("绑了钩子还回投，等于同一结论说两遍: deliver=%d", n)
	}
}

// 对照组：没绑钩子的调用方仍然只走 B13 回投（向后兼容，语义不变）。
func TestTaskWithoutHookStillDelivers(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)
	sink := &countingSink{}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{Task: "没绑钩子的后台任务", Scope: Scope{Kind: "private", UserID: "u2"}, Notify: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
	// Wait 返回时 recordResult 已经跑完（回投是同步做的），不需要再等。
	if n := d.count(); n != 1 {
		t.Fatalf("没绑钩子的任务应回投一次, deliver=%d", n)
	}
	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("没有 HookTarget 的任务不该产生钩子: %+v", got)
	}
}

// 🔴 B24c ③-a：前台等待窗口内完成 → 不绑钩子、不跑额外一轮，结果只回到本次
// 工具输出里（主 agent 本来就在跑）。
func TestForegroundCompletionInWindowBindsNoHook(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	sink := &countingSink{}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{Task: "前台任务", Scope: Scope{Kind: "private", UserID: "u3"}, Notify: false}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	done, _ := m.Check(task.ID)
	if done.Hook != nil {
		t.Fatal("前台等待的任务在派发时不应绑钩子")
	}
	r.gate <- struct{}{}
	waited, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
	if !ok || waited.Status != StatusSucceeded {
		t.Fatalf("前台任务应在上限内完成: %+v", waited)
	}
	if len(sink.snapshot()) != 0 {
		t.Fatal("前台窗口内完成的任务不许再触发一轮")
	}
}

// 🔴 B24c ③-c：前台等待超时 → 转后台的同一步补绑钩子，终态交给钩子唤醒。
func TestEnableDeliveryWithHookBindsHookOnlyAfterTimeout(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)
	sink := &countingSink{}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{Task: "超时转后台", Scope: Scope{Kind: "private", UserID: "u4"}, Notify: false}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	// 前台窗口到期：调用方看到的还是“没结束”，此刻补绑钩子。
	snap, finished := m.EnableDeliveryWithHook(task.ID, hookTarget(77))
	if finished {
		t.Fatalf("任务仍在运行，不应报告已结束: %+v", snap)
	}
	if snap.Hook == nil || snap.Hook.ParentSession != 77 {
		t.Fatalf("转后台时必须绑上钩子: %+v", snap.Hook)
	}
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
	got := sink.snapshot()
	if len(got) != 1 || got[0].Hook == nil || got[0].Hook.ParentSession != 77 {
		t.Fatalf("转后台后的终态应交给钩子: %+v", got)
	}
	if n := d.count(); n != 0 {
		t.Fatalf("补绑钩子后不得再回投: deliver=%d", n)
	}
}

// 转换瞬间任务刚好结束：不绑钩子也不回投，把结果直接交给调用方（一次输出）。
func TestEnableDeliveryWithHookOnFinishedTaskDoesNotDoubleOutput(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)
	sink := &countingSink{}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{Task: "刚好结束", Scope: Scope{Kind: "private", UserID: "u5"}, Notify: false}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
	snap, finished := m.EnableDeliveryWithHook(task.ID, hookTarget(88))
	if !finished {
		t.Fatalf("任务已终态，应报告 finished: %+v", snap)
	}
	if snap.Hook != nil {
		t.Fatal("已终态的任务不该补绑钩子（钩子事件已经错过，绑了也不会跑）")
	}
	if n := d.count(); n != 0 {
		t.Fatalf("调用方已经拿到结果，不得再回投一次: deliver=%d", n)
	}
	if len(sink.snapshot()) != 0 {
		t.Fatal("这个任务从头到尾没有钩子，不该有事件")
	}
}

// 没有可绑的父会话时（h=nil）必须退回旧语义：转后台照样回投。
func TestEnableDeliveryWithNilHookFallsBackToDelivery(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)

	task, err := m.Spawn(Spec{Task: "无父会话", Scope: Scope{Kind: "private", UserID: "u6"}, Notify: false}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	if _, finished := m.EnableDeliveryWithHook(task.ID, nil); finished {
		t.Fatal("任务仍在运行")
	}
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
	// 回投是同步发生的；Wait 返回即已确定，无需再等。
	if n := d.count(); n != 1 {
		t.Fatalf("没有钩子时必须回投一次, deliver=%d", n)
	}
}

// 失败类别与进展必须随终态一起被快照带出去，钩子注入才有事实可写。
func TestSnapshotCarriesFailureKindAndProgress(t *testing.T) {
	m, _ := startManager(t, Config{})
	m.SetRunner(failingRunner{})

	task, err := m.Spawn(Spec{Task: "注定失败", Scope: Scope{Kind: "private", UserID: "u7"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	done, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
	if !ok || done.Status != StatusFailed {
		t.Fatalf("任务应失败: %+v", done)
	}
	if done.ErrorKind != "执行错误" {
		t.Fatalf("失败类别没有带出来: %q", done.ErrorKind)
	}
	if done.Progress == "" {
		t.Fatal("失败前已完成什么没有被带出来")
	}
}

type failingRunner struct{}

func (failingRunner) Run(context.Context, RunRequest) (RunResult, error) {
	return RunResult{ErrorKind: "执行错误", Progress: "已完成 2 轮、3 次工具调用"}, errTestFailure
}

var errTestFailure = &testFailureError{}

type testFailureError struct{}

func (*testFailureError) Error() string { return "boom" }
