package subagent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateRunner 是可控的 fake：每个任务先报告 started，然后要么等 gate 放行，
// 要么在 ctx 取消时退出。released 计数用于断言“取消真的中断了底层”。
type gateRunner struct {
	started  chan string
	gate     chan struct{}
	released atomic.Int32
}

func newGateRunner() *gateRunner {
	return &gateRunner{started: make(chan string, 32), gate: make(chan struct{}, 32)}
}

func (r *gateRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	select {
	case r.started <- req.TaskID:
	default:
	}
	select {
	case <-r.gate:
		return RunResult{Summary: "ok:" + req.TaskID, Output: "done " + req.Task}, nil
	case <-ctx.Done():
		r.released.Add(1)
		return RunResult{}, ctx.Err()
	}
}

func waitStarts(t *testing.T, ch <-chan string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("只观察到 %d/%d 个任务启动", i, n)
		}
	}
}

func startManager(t *testing.T, cfg Config) (*Manager, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := New(cfg)
	m.Start(ctx)
	t.Cleanup(func() {
		done, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		m.Stop(done)
		cancel()
	})
	return m, cancel
}

func TestSpawnReturnsBeforeRunnerFinishes(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)

	startedAt := time.Now()
	task, err := m.Spawn(Spec{Task: "跑一个很长的构建", Scope: Scope{Kind: "private", UserID: "u1"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(startedAt); elapsed > 200*time.Millisecond {
		t.Fatalf("Spawn 应立刻返回，实际耗时 %s", elapsed)
	}
	waitStarts(t, r.started, 1)
	if snap, _ := m.Check(task.ID); snap.Status != StatusRunning {
		t.Fatalf("任务应在运行，状态=%s", snap.Status)
	}

	r.gate <- struct{}{}
	done, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
	if !ok || done.Status != StatusSucceeded {
		t.Fatalf("任务应成功结束: %+v ok=%v", done, ok)
	}
}

func TestPerSessionConcurrencyLimitQueuesInsteadOfFailing(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{MaxPerSession: 2})
	m.SetRunner(r)
	scope := Scope{Kind: "private", UserID: "u1"}

	var ids []string
	for i := 0; i < 3; i++ {
		// B22 ② 之后同一 scope 的相同 task 会被去重，这里要测的是并发上限与排队，
		// 所以三个任务必须真的不同（断言未改动：第 3 个仍应排队而不是报错）。
		task, err := m.Spawn(Spec{Task: fmt.Sprintf("任务-%d", i), Scope: scope}, 0)
		if err != nil {
			t.Fatalf("第 %d 个任务不应报错（应排队）: %v", i+1, err)
		}
		ids = append(ids, task.ID)
	}
	waitStarts(t, r.started, 2)

	if snap, _ := m.Check(ids[2]); snap.Status != StatusQueued {
		t.Fatalf("第三个任务应排队，实际状态=%s", snap.Status)
	}
	// 放行一个，队列里的第三个应被启动。
	r.gate <- struct{}{}
	waitStarts(t, r.started, 1)
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, _ := m.Check(ids[2])
		if snap.Status == StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("排队任务未被调度，状态=%s", snap.Status)
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.gate <- struct{}{}
	r.gate <- struct{}{}
	for _, id := range ids {
		if _, ok := m.Wait(context.Background(), id, 2*time.Second); !ok {
			t.Fatalf("任务 %s 未结束", id)
		}
	}
}

func TestBuildModeIsGloballySerial(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{MaxBuildGlobal: 1})
	m.SetRunner(r)

	first, err := m.Spawn(Spec{Task: "构建 A", Mode: ModeBuild, Scope: Scope{Kind: "private", UserID: "u1"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Spawn(Spec{Task: "构建 B", Mode: ModeBuild, Scope: Scope{Kind: "private", UserID: "u2"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	if snap, _ := m.Check(second.ID); snap.Status != StatusQueued {
		t.Fatalf("全局构建并发应为 1，第二个应排队，实际=%s", snap.Status)
	}
	r.gate <- struct{}{}
	_ = first
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	for _, id := range []string{first.ID, second.ID} {
		if _, ok := m.Wait(context.Background(), id, 2*time.Second); !ok {
			t.Fatalf("构建任务 %s 未结束", id)
		}
	}
}

func TestDepthLimitRejectsNestedSpawn(t *testing.T) {
	m, _ := startManager(t, Config{MaxDepth: 0})
	m.SetRunner(newGateRunner())
	if _, err := m.Spawn(Spec{Task: "子代理再开子代理", Scope: Scope{Kind: "private", UserID: "u1"}}, 1); !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("默认配置下子代理 spawn 应被拒绝，err=%v", err)
	}
	if _, err := m.Spawn(Spec{Task: "主会话任务", Scope: Scope{Kind: "private", UserID: "u1"}}, 0); err != nil {
		t.Fatalf("主会话应允许 spawn: %v", err)
	}

	m2, _ := startManager(t, Config{MaxDepth: 1})
	m2.SetRunner(newGateRunner())
	if _, err := m2.Spawn(Spec{Task: "第一层", Scope: Scope{Kind: "private", UserID: "u1"}}, 1); err != nil {
		t.Fatalf("MaxDepth=1 时应允许第一层子代理再 spawn: %v", err)
	}
	if _, err := m2.Spawn(Spec{Task: "第二层", Scope: Scope{Kind: "private", UserID: "u1"}}, 2); !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("MaxDepth=1 时第二层应被拒绝，err=%v", err)
	}
}

func TestCancelReallyInterruptsRunner(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	task, err := m.Spawn(Spec{Task: "卡住的任务", Scope: Scope{Kind: "private", UserID: "u1"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)

	done, err := m.Cancel(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCanceled {
		t.Fatalf("状态应为 canceled，实际=%s", done.Status)
	}
	if r.released.Load() != 1 {
		t.Fatalf("底层 context 未被取消，released=%d", r.released.Load())
	}
}

func TestTimeoutInterruptsRunner(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	task, err := m.Spawn(Spec{Task: "超时任务", Scope: Scope{Kind: "private", UserID: "u1"}, Timeout: 40 * time.Millisecond}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	done, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
	if !ok || done.Status != StatusTimeout {
		t.Fatalf("应超时结束，实际: %+v ok=%v", done, ok)
	}
	if r.released.Load() != 1 {
		t.Fatalf("超时未中断底层，released=%d", r.released.Load())
	}
}

func TestQueueFullIsReportedNotBlocked(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{QueueSize: 1, MaxPerSession: 1})
	m.SetRunner(r)
	scope := Scope{Kind: "private", UserID: "u1"}
	if _, err := m.Spawn(Spec{Task: "运行中", Scope: scope}, 0); err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	if _, err := m.Spawn(Spec{Task: "排队", Scope: scope}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Spawn(Spec{Task: "溢出", Scope: scope}, 0); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队列满应立刻报错，err=%v", err)
	}
}

func TestStopDrainsQueueAndCancelsRunning(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{MaxPerSession: 1})
	m.SetRunner(r)
	scope := Scope{Kind: "private", UserID: "u1"}
	first, _ := m.Spawn(Spec{Task: "运行中", Scope: scope}, 0)
	second, _ := m.Spawn(Spec{Task: "排队中", Scope: scope}, 0)
	waitStarts(t, r.started, 1)

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if snap, _ := m.Check(first.ID); snap.Status != StatusCanceled {
		t.Fatalf("运行中任务应被取消，实际=%s", snap.Status)
	}
	if snap, _ := m.Check(second.ID); snap.Status != StatusCanceled {
		t.Fatalf("排队任务应被取消，实际=%s", snap.Status)
	}
}

type recordingDeliverer struct {
	mu    sync.Mutex
	tasks []Task
}

func (d *recordingDeliverer) Deliver(_ context.Context, t Task) Delivery {
	d.mu.Lock()
	d.tasks = append(d.tasks, t)
	d.mu.Unlock()
	return Delivery{Pushed: true}
}

func (d *recordingDeliverer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.tasks)
}

func TestDeliveryRunsOnlyForNotifiedTasks(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	d := &recordingDeliverer{}
	m.SetDeliverer(d)

	task, _ := m.Spawn(Spec{Task: "后台任务", Scope: Scope{Kind: "private", UserID: "u1"}, Notify: true}, 0)
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	done, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
	if !ok || done.Status != StatusSucceeded {
		t.Fatalf("任务应成功: %+v", done)
	}
	deadline := time.Now().Add(2 * time.Second)
	for d.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if d.count() != 1 {
		t.Fatalf("Notify=true 的任务应回投一次，实际=%d", d.count())
	}

	foreground, _ := m.Spawn(Spec{Task: "前台任务", Scope: Scope{Kind: "private", UserID: "u2"}, Notify: false}, 0)
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	if _, ok := m.Wait(context.Background(), foreground.ID, 2*time.Second); !ok {
		t.Fatal("前台任务未结束")
	}
	time.Sleep(50 * time.Millisecond)
	if d.count() != 1 {
		t.Fatalf("Notify=false 的前台任务不应回投，实际=%d", d.count())
	}
}
