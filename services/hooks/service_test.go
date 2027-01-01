package hooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	hookstore "gobot/store/hooks"
)

type fakeRunner struct {
	mu      sync.Mutex
	rounds  int
	events  int
	batches []TurnRequest
	err     error
}

func (f *fakeRunner) RunHookTurn(ctx context.Context, req TurnRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rounds++
	f.events += len(req.Events)
	f.batches = append(f.batches, req)
	return "ok", f.err
}

func (f *fakeRunner) snapshot() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rounds, f.events
}

type fakeValidator struct {
	mu   sync.Mutex
	bad  map[int64]bool
	seen []int64
}

func (v *fakeValidator) Valid(parent int64, scope, gid, uid string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.seen = append(v.seen, parent)
	if v.bad[parent] {
		return errors.New("父会话无效")
	}
	return nil
}

func newService(t *testing.T, r Runner, v Validator, cfg Config) (*Service, *hookstore.Store) {
	t.Helper()
	st, err := hookstore.New(t.TempDir(), hookstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if cfg.MergeWindow == 0 {
		cfg.MergeWindow = time.Millisecond
	}
	return New(st, r, v, cfg), st
}

func enqueue(t *testing.T, svc *Service, task string, parent int64) {
	t.Helper()
	if err := svc.Enqueue(hookstore.Event{
		ParentSession: parent, Scope: "private", UserID: "u1", ActorID: "u1",
		TaskID: task, Event: "finished", Status: hookstore.StatusPending,
		Payload: "SECRET_TASK_BODY_SHOULD_NOT_BE_LOGGED",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTenCompletionsMergeIntoOneRound(t *testing.T) {
	r := &fakeRunner{}
	var logs []string
	svc, _ := newService(t, r, &fakeValidator{}, Config{MaxBatch: 10, Logf: func(f string, a ...interface{}) {
		logs = append(logs, fmt.Sprintf(f, a...))
	}})
	for i := 0; i < 10; i++ {
		enqueue(t, svc, "task-"+string(rune('a'+i)), 1)
	}
	svc.tick(context.Background())
	rounds, events := r.snapshot()
	if rounds != 1 || events != 10 {
		t.Fatalf("10 个任务同时完成必须合成 1 轮（合并上限 10），实际 rounds=%d events=%d", rounds, events)
	}
	stats := svc.Stats()
	if stats.Rounds != 1 || stats.Fired != 10 {
		t.Fatalf("stats=%+v", stats)
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, "SECRET_TASK_BODY_SHOULD_NOT_BE_LOGGED") {
		t.Fatal("钩子日志泄露了正文")
	}
	if !strings.Contains(joined, "merged=10") {
		t.Fatalf("缺少 merged 计数日志:\n%s", joined)
	}
}

func TestEnqueueIsDeduplicated(t *testing.T) {
	r := &fakeRunner{}
	svc, _ := newService(t, r, &fakeValidator{}, Config{})
	enqueue(t, svc, "task-1", 1)
	enqueue(t, svc, "task-1", 1)
	if svc.Stats().Accepted != 1 || svc.Stats().Duplicates != 1 {
		t.Fatalf("dedup stats=%+v", svc.Stats())
	}
	svc.tick(context.Background())
	if rounds, events := r.snapshot(); rounds != 1 || events != 1 {
		t.Fatalf("重复事件不得跑两轮: rounds=%d events=%d", rounds, events)
	}
}

func TestHourlyLimitDropsAndCounts(t *testing.T) {
	r := &fakeRunner{}
	svc, st := newService(t, r, &fakeValidator{}, Config{MaxRoundsPerHour: 1, MaxBatch: 10})
	enqueue(t, svc, "task-1", 1)
	enqueue(t, svc, "task-2", 1)
	svc.tick(context.Background())
	if rounds, _ := r.snapshot(); rounds != 1 {
		t.Fatalf("第一轮应执行, rounds=%d", rounds)
	}
	enqueue(t, svc, "task-3", 1)
	enqueue(t, svc, "task-4", 1)
	svc.tick(context.Background())
	if rounds, events := r.snapshot(); rounds != 1 || events != 2 {
		t.Fatalf("超限后不应再跑模型: rounds=%d events=%d", rounds, events)
	}
	if svc.Stats().DroppedLimit != 2 {
		t.Fatalf("超限丢弃未计数: %+v", svc.Stats())
	}
	counts, _ := st.Counts()
	if counts[hookstore.StatusDropped] != 2 {
		t.Fatalf("超限事件应落库为 dropped: %v", counts)
	}
}

func TestRestartCompensationThreeStates(t *testing.T) {
	r := &fakeRunner{}
	v := &fakeValidator{bad: map[int64]bool{3: true}}
	svc, st := newService(t, r, v, Config{MaxBatch: 10})
	// 1) task finished but hook never fired -> pending + valid parent -> fire.
	enqueue(t, svc, "done-pending", 1)
	// 2) task still running -> waiting + fresh -> keep waiting.
	if err := svc.Enqueue(hookstore.Event{
		ParentSession: 2, Scope: "private", UserID: "u2", TaskID: "still-running", Event: "finished",
		Status: hookstore.StatusWaiting,
	}); err != nil {
		t.Fatal(err)
	}
	// 3) parent deleted -> pending + invalid -> drop with one log line.
	enqueue(t, svc, "parent-gone", 3)
	svc.recover(context.Background())
	svc.tick(context.Background())
	rounds, events := r.snapshot()
	if rounds != 1 || events != 1 {
		t.Fatalf("只有已完成的 pending 应触发一次: rounds=%d events=%d", rounds, events)
	}
	counts, _ := st.Counts()
	if counts[hookstore.StatusWaiting] != 1 {
		t.Fatalf("仍在跑的任务应保留 waiting: %v", counts)
	}
	if counts[hookstore.StatusDropped] != 1 {
		t.Fatalf("父会话已删应丢弃: %v", counts)
	}
	if svc.Stats().DroppedInvalid != 1 {
		t.Fatalf("丢弃未计数: %+v", svc.Stats())
	}
}

func TestInvalidParentNeverCallsRunner(t *testing.T) {
	r := &fakeRunner{}
	v := &fakeValidator{bad: map[int64]bool{99: true}}
	svc, _ := newService(t, r, v, Config{})
	enqueue(t, svc, "task-99", 99)
	svc.tick(context.Background())
	if rounds, _ := r.snapshot(); rounds != 0 {
		t.Fatalf("无效父会话不得触发模型, rounds=%d", rounds)
	}
	if svc.Stats().DroppedInvalid != 1 {
		t.Fatalf("stats=%+v", svc.Stats())
	}
}

func TestPermanentErrorDropsInsteadOfRetrying(t *testing.T) {
	r := &fakeRunner{err: ErrPermanent}
	svc, st := newService(t, r, &fakeValidator{}, Config{MaxAttempts: 3})
	enqueue(t, svc, "task-perm", 1)
	svc.tick(context.Background())
	counts, _ := st.Counts()
	if counts[hookstore.StatusDropped] != 1 {
		t.Fatalf("永久错误应 dropped: %v", counts)
	}
	if svc.Stats().Retried != 0 {
		t.Fatalf("永久错误不应重试: %+v", svc.Stats())
	}
}

func TestGroupGoneIsDroppedWithoutRetry(t *testing.T) {
	r := &fakeRunner{}
	svc, st := newService(t, r, &fakeValidator{}, Config{
		GroupAlive: func(gid string) (bool, error) { return false, nil },
	})
	if err := svc.Enqueue(hookstore.Event{
		ParentSession: 1, Scope: "group", GroupID: "G", ActorID: "u1",
		TaskID: "task-group", Event: "finished", Status: hookstore.StatusPending,
	}); err != nil {
		t.Fatal(err)
	}
	svc.tick(context.Background())
	if rounds, _ := r.snapshot(); rounds != 0 {
		t.Fatal("群已解散不得再跑模型")
	}
	counts, _ := st.Counts()
	if counts[hookstore.StatusDropped] != 1 {
		t.Fatalf("群已解散应丢弃: %v", counts)
	}
}

func TestAlreadyHandledCountsAsFired(t *testing.T) {
	r := &fakeRunner{err: ErrAlreadyHandled}
	svc, st := newService(t, r, &fakeValidator{}, Config{})
	enqueue(t, svc, "task-done", 1)
	svc.tick(context.Background())
	counts, _ := st.Counts()
	if counts[hookstore.StatusFired] != 1 {
		t.Fatalf("已处理的批次应记为 fired: %v", counts)
	}
}
