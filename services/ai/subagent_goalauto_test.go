package ai

import (
	"context"
	"strings"
	"testing"

	"gobot/core"
	"gobot/services/subagent"
)

func coreEventContext(uid string) context.Context {
	return core.WithEvent(context.Background(), securityEvent(uid, "", "spawn"))
}

// B23 ②：传了 goal 却没传 task_mode 时自动按 goal 处理，并在返回里说明。
// 真机 step 489/509/532 三个轮次撞同一个错，说明拒绝让模型重试没有意义。
func TestSpawnAutoGoalWhenTaskModeMissing(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := coreEventContext("1")

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":        "补完 la-model 的 B23 自动 goal 用例",
		"goal":        "lib.rs 里有真实实现",
		"goal_checks": []interface{}{"cargo build -p la-model"},
		"background":  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "已自动按 task_mode=goal 处理") {
		t.Fatalf("返回必须说明自动按 goal 处理: %s", out)
	}
	if !strings.Contains(out, "task_mode=goal") {
		t.Fatalf("返回应显示生效的 task_mode: %s", out)
	}
	id := taskIDFrom(out)
	if id == "" {
		t.Fatalf("没有 task_id: %s", out)
	}
	task, err := s.subagents.Check(id)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskMode != subagent.TaskModeGoal {
		t.Fatalf("任务模式 = %q, want goal", task.TaskMode)
	}
}

// 两者都传：尊重显式 task_mode=goal，不再附加“自动”说明。
func TestSpawnExplicitGoalModeHasNoAutoNote(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := coreEventContext("1")

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":        "补完 la-model 的显式 goal 用例",
		"task_mode":   "goal",
		"goal":        "lib.rs 里有真实实现",
		"goal_checks": []interface{}{"cargo build -p la-model"},
		"background":  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "已自动按") {
		t.Fatalf("显式指定 task_mode 时不应说自动: %s", out)
	}
	if taskIDFrom(out) == "" {
		t.Fatalf("没有 task_id: %s", out)
	}
}

// 只传 task_mode=goal 没有 goal_checks：仍然要拒绝（没有检查就无法判定）。
func TestSpawnGoalWithoutChecksIsRejected(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := coreEventContext("1")

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":      "补完 la-model 的无检查用例",
		"task_mode": "goal",
		"goal":      "看起来对",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "至少一条可执行的验收检查") {
		t.Fatalf("无检查的 goal 必须被拒: %s", out)
	}
	if taskIDFrom(out) != "" {
		t.Fatalf("不应创建任务: %s", out)
	}
}

// 显式 normal/plan 与 goal 参数同时出现：仍然拒绝（这是真的参数冲突）。
func TestSpawnExplicitNormalWithGoalIsRejected(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := coreEventContext("1")

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":      "补完 la-model 的冲突用例",
		"task_mode": "normal",
		"goal":      "lib.rs 里有真实实现",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "只能与 task_mode=goal 一起使用") {
		t.Fatalf("显式 normal + goal 必须被拒: %s", out)
	}
}

// 都不传：保持 normal，行为不变。
func TestSpawnWithoutGoalStaysNormal(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := coreEventContext("1")

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "补完 la-model 的普通用例",
		"background": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "task_mode=") || strings.Contains(out, "已自动按") {
		t.Fatalf("普通任务不应出现 goal 说明: %s", out)
	}
	id := taskIDFrom(out)
	if id == "" {
		t.Fatalf("没有 task_id: %s", out)
	}
	task, err := s.subagents.Check(id)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskMode != subagent.TaskModeNormal {
		t.Fatalf("任务模式 = %q, want normal", task.TaskMode)
	}
}
