package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// B18 之前入队的任务 JSON 没有新字段，解码后必须保持零值，
// 再由 NormalizeSpec 落到 normal/默认预设，行为与旧版一致。
func TestSpecDecodesLegacyJSON(t *testing.T) {
	raw := `{"Task":"旧任务","Mode":"general","Summary":"s","Scope":{"Kind":"private","UserID":"u1"},"ActorID":"u1","Notify":true}`
	var spec Spec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Prompt.IsZero() || spec.TaskMode != "" || spec.Model != "" || spec.WorkDir != "" {
		t.Fatalf("旧 JSON 不应凭空产生新字段: %+v", spec)
	}
	normalized, err := NormalizeSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	if normalized.TaskMode != TaskModeNormal {
		t.Fatalf("task_mode = %q, want normal", normalized.TaskMode)
	}
	if !normalized.Prompt.IsZero() {
		t.Fatalf("空 prompt 应保持空（运行时按 subagent 预设）: %+v", normalized.Prompt)
	}
}

// prompt 既接受字符串简写（预设名），也接受三选一对象。
func TestPromptSpecDecodesStringAndObject(t *testing.T) {
	var spec Spec
	if err := json.Unmarshal([]byte(`{"Task":"t","prompt":"code"}`), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Prompt.Preset != "code" || spec.Prompt.Kind() != "preset" {
		t.Fatalf("字符串 prompt 未按预设解码: %+v", spec.Prompt)
	}
	if err := json.Unmarshal([]byte(`{"Task":"t","prompt":{"inline":"内联"}}`), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Prompt.Inline != "内联" || spec.Prompt.Kind() != "inline" {
		t.Fatalf("对象 prompt 解码失败: %+v", spec.Prompt)
	}
}

func TestNormalizeSpecValidation(t *testing.T) {
	base := Spec{Task: "t", Scope: Scope{Kind: "private", UserID: "u1"}}

	cases := []struct {
		name string
		edit func(*Spec)
	}{
		{"ambiguous-prompt", func(s *Spec) { s.Prompt = PromptSpec{Preset: "code", Inline: "x"} }},
		{"unknown-preset", func(s *Spec) { s.Prompt = PromptSpec{Preset: "turbo"} }},
		{"unknown-task-mode", func(s *Spec) { s.TaskMode = "autopilot" }},
		{"goal-without-goal-mode", func(s *Spec) { s.Goal = Goal{Checks: []string{"x"}} }},
		{"unknown-thinking", func(s *Spec) { s.Thinking = "max" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base
			tc.edit(&spec)
			if _, err := NormalizeSpec(spec); err == nil {
				t.Fatal("应被拒绝")
			}
		})
	}

	capped := base
	capped.Timeout = 10 * time.Hour
	capped.TaskMode = TaskModeGoal
	capped.Goal = Goal{Checks: []string{"ok"}, MaxIterations: 99, MaxTokens: 1 << 30}
	got, err := NormalizeSpec(capped)
	if err != nil {
		t.Fatal(err)
	}
	if got.Timeout != MaxTimeout {
		t.Fatalf("timeout 未收敛: %s", got.Timeout)
	}
	if got.Goal.MaxIterations != GoalMaxIterations || got.Goal.MaxTokens != GoalMaxTokens {
		t.Fatalf("goal 预算未收敛: %+v", got.Goal)
	}
}

type captureRunner struct {
	req     chan RunRequest
	release chan struct{}
}

func (r *captureRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	select {
	case r.req <- req:
	default:
	}
	select {
	case <-r.release:
		return RunResult{Summary: "ok", Output: "done"}, nil
	case <-ctx.Done():
		return RunResult{}, ctx.Err()
	}
}

// 规格字段必须原样穿到 Runner，并出现在任务快照里（工具输出/日志可读）。
func TestSpecCarriesIntoRunRequestAndSnapshot(t *testing.T) {
	r := &captureRunner{req: make(chan RunRequest, 1), release: make(chan struct{})}
	m, _ := startManager(t, Config{MaxDepth: 0})
	m.SetRunner(r)

	spec := Spec{
		Task:     "改代码",
		Mode:     ModeBuild,
		Scope:    Scope{Kind: "private", UserID: "u1"},
		ActorID:  "u1",
		Prompt:   PromptSpec{Preset: "code"},
		Model:    "m1",
		Thinking: "high",
		Compact:  1234,
		WorkDir:  "sub",
		TaskMode: TaskModeGoal,
		Goal: Goal{
			Criteria: "测试通过",
			Checks:   []string{"go test ./..."},
		},
	}
	task, err := m.Spawn(spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got RunRequest
	select {
	case got = <-r.req:
	case <-time.After(2 * time.Second):
		t.Fatal("runner 未收到任务")
	}
	if got.Prompt.Preset != "code" || got.Model != "m1" || got.Thinking != "high" || got.Compact != 1234 || got.WorkDir != "sub" {
		t.Fatalf("规格丢失: %+v", got)
	}
	if got.TaskMode != TaskModeGoal || got.Goal.Criteria != "测试通过" || len(got.Goal.Checks) != 1 {
		t.Fatalf("task_mode/goal 丢失: %+v", got)
	}
	if got.Goal.MaxIterations != GoalDefaultIterations || got.Goal.MaxTokens != GoalDefaultTokens {
		t.Fatalf("goal 默认预算未补齐: %+v", got.Goal)
	}
	if got.Timeout != DefaultTimeout {
		t.Fatalf("timeout = %s, want default", got.Timeout)
	}

	snap, err := m.Check(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.TaskMode != TaskModeGoal || snap.PromptName != "code" || snap.Model != "m1" || snap.WorkDir != "sub" {
		t.Fatalf("快照丢失规格: %+v", snap)
	}

	close(r.release)
	if _, ok := m.Wait(context.Background(), task.ID, 2*time.Second); !ok {
		t.Fatal("任务未结束")
	}
}

func TestManagerRejectsBadSpec(t *testing.T) {
	m, _ := startManager(t, Config{})
	m.SetRunner(&captureRunner{req: make(chan RunRequest, 1), release: make(chan struct{})})
	if _, err := m.Spawn(Spec{Task: "t", Prompt: PromptSpec{Preset: "code", Inline: "x"}}, 0); !errors.Is(err, ErrBadSpec) {
		t.Fatalf("坏规格应返回 ErrBadSpec, got %v", err)
	}
}

func TestLimitsReflectConfig(t *testing.T) {
	m := New(Config{MaxPerSession: 3, MaxBuildGlobal: 2, MaxDepth: 1, DefaultTimeout: 5 * time.Minute, QueueSize: 9})
	l := m.Limits()
	if l.MaxPerSession != 3 || l.MaxBuildGlobal != 2 || l.MaxDepth != 1 || l.DefaultTimeout != 5*time.Minute || l.QueueSize != 9 {
		t.Fatalf("limits 未反映配置: %+v", l)
	}
	if l.GoalIterations != GoalMaxIterations || l.GoalTokens != GoalDefaultTokens {
		t.Fatalf("goal 预算未暴露: %+v", l)
	}
}
