package subagent

import (
	"context"
	"errors"
	"testing"
	"time"
)

// B22 ②：同一 scope 内归一化后 task/goal 相同的任务不许重复派发。
// 真机 run=89 第 19、20 步就是同一个 goal 又派了一遍。
func TestSpawnDeduplicatesSameTaskInScope(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	scope := Scope{Kind: "private", UserID: "u1"}
	spec := Spec{Task: "把 la-model 的空壳 crate 补完", Scope: scope}

	first, err := m.Spawn(spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)

	// 空白差异不算不同任务。
	second, err := m.Spawn(Spec{Task: "  把 la-model 的空壳 crate   补完 ", Scope: scope}, 0)
	if !errors.Is(err, ErrDuplicateTask) {
		t.Fatalf("第二次应被去重，实际 err=%v", err)
	}
	var duplicate *DuplicateTaskError
	if !errors.As(err, &duplicate) {
		t.Fatalf("错误类型应携带已有任务: %T", err)
	}
	if second.ID != first.ID || duplicate.Task.ID != first.ID {
		t.Fatalf("去重应返回已有 task_id: first=%s second=%s dup=%s", first.ID, second.ID, duplicate.Task.ID)
	}
	if stats := m.Stats(); stats.Submitted != 1 || stats.Deduplicated != 1 {
		t.Fatalf("只应创建 1 个任务并记 1 次去重: %+v", stats)
	}

	// 不同 scope 是不同任务。
	other, err := m.Spawn(Spec{Task: spec.Task, Scope: Scope{Kind: "private", UserID: "u2"}}, 0)
	if err != nil || other.ID == first.ID {
		t.Fatalf("不同 scope 不应被去重: %+v %v", other, err)
	}

	// goal 检查不同 → 不是同一任务。
	goalSpec := Spec{Task: "补完 la-model", Scope: scope, TaskMode: TaskModeGoal,
		Goal: Goal{Checks: []string{"cargo test -p la-model"}}}
	if _, err := m.Spawn(goalSpec, 0); err != nil {
		t.Fatal(err)
	}
	goalSpec2 := goalSpec
	goalSpec2.Goal = Goal{Checks: []string{"cargo build -p la-model"}}
	if _, err := m.Spawn(goalSpec2, 0); err != nil {
		t.Fatalf("不同 goal_checks 不应被去重: %v", err)
	}
}

// 去重窗口过期后允许重新派发；窗口由 Config.DedupTTL 控制。
func TestSpawnDedupExpiresAfterTTL(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	r := newGateRunner()
	m, _ := startManager(t, Config{DedupTTL: 30 * time.Second, Now: clock})
	m.SetRunner(r)
	spec := Spec{Task: "跑一遍完整测试", Scope: Scope{Kind: "private", UserID: "u1"}}

	if _, err := m.Spawn(spec, 0); err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	if _, err := m.Spawn(spec, 0); !errors.Is(err, ErrDuplicateTask) {
		t.Fatalf("窗口内应去重: %v", err)
	}

	now = now.Add(31 * time.Second)
	if _, err := m.Spawn(spec, 0); err != nil {
		t.Fatalf("窗口过期后应允许重新派发: %v", err)
	}
	if stats := m.Stats(); stats.Submitted != 2 {
		t.Fatalf("过期后应重新创建任务: %+v", stats)
	}
}

// B23 ③：去重键策略可配置。
// strict 模式把 workdir 与 task_mode 并入键：同一句“继续开发”指向不同仓库时
// 不是同一个任务，不能并掉。off 模式关闭去重（排障用）。
func TestSpawnDedupKeyModeConfigurable(t *testing.T) {
	scope := Scope{Kind: "private", UserID: "u1"}

	t.Run("strict-separates-workdir", func(t *testing.T) {
		r := newGateRunner()
		m, _ := startManager(t, Config{DedupKeyMode: DedupKeyStrict})
		m.SetRunner(r)

		first, err := m.Spawn(Spec{Task: "继续开发", Scope: scope, WorkDir: "repo-a"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		waitStarts(t, r.started, 1)
		if _, err := m.Spawn(Spec{Task: "继续开发", Scope: scope, WorkDir: "repo-a"}, 0); !errors.Is(err, ErrDuplicateTask) {
			t.Fatalf("同 workdir 应去重: %v", err)
		}
		second, err := m.Spawn(Spec{Task: "继续开发", Scope: scope, WorkDir: "repo-b"}, 0)
		if err != nil {
			t.Fatalf("不同 workdir 不应去重: %v", err)
		}
		if second.ID == first.ID {
			t.Fatal("不同 workdir 复用了同一个 task_id")
		}
	})

	t.Run("off-disables-dedup", func(t *testing.T) {
		r := newGateRunner()
		m, _ := startManager(t, Config{DedupKeyMode: DedupKeyOff})
		m.SetRunner(r)

		first, err := m.Spawn(Spec{Task: "继续开发", Scope: scope}, 0)
		if err != nil {
			t.Fatal(err)
		}
		second, err := m.Spawn(Spec{Task: "继续开发", Scope: scope}, 0)
		if err != nil {
			t.Fatalf("off 模式不应去重: %v", err)
		}
		if second.ID == first.ID {
			t.Fatal("off 模式仍复用了同一个 task_id")
		}
		if stats := m.Stats(); stats.Submitted != 2 || stats.Deduplicated != 0 {
			t.Fatalf("off 模式应创建 2 个任务且不记去重: %+v", stats)
		}
	})

	t.Run("unknown-mode-falls-back-to-task", func(t *testing.T) {
		if got := (Config{DedupKeyMode: "bogus"}).withDefaults().DedupKeyMode; got != DedupKeyTask {
			t.Fatalf("未知策略应回落到 task, got %q", got)
		}
		if got := (Config{}).withDefaults().DedupKeyMode; got != DedupKeyTask {
			t.Fatalf("空策略应为 task, got %q", got)
		}
		if got := (Config{DedupKeyMode: " STRICT "}).withDefaults().DedupKeyMode; got != DedupKeyStrict {
			t.Fatalf("策略应大小写/空白归一, got %q", got)
		}
	})
}

// 拒绝重复派发不影响任务本身：已有任务仍然可以被查询与等待。
func TestDeduplicatedSpawnKeepsExistingTaskUsable(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	spec := Spec{Task: "写一份报告", Scope: Scope{Kind: "group", GroupID: "7"}}

	first, err := m.Spawn(spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	if _, err := m.Spawn(spec, 0); !errors.Is(err, ErrDuplicateTask) {
		t.Fatalf("应去重: %v", err)
	}
	r.gate <- struct{}{}
	done, ok := m.Wait(context.Background(), first.ID, 2*time.Second)
	if !ok || done.Status != StatusSucceeded {
		t.Fatalf("已有任务应正常完成: %+v ok=%v", done, ok)
	}
}
