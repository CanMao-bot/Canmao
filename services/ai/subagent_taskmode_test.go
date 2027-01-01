package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"gobot/core"
	"gobot/services/subagent"
)

// plan 模式：程序侧白名单 + 执行器闸门双保险。模型请求副作用工具时，
// 回调一次都不能被调用。
func TestPlanModeBlocksSideEffectTools(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)

	effectCalls := 0
	readCalls := 0
	write := NewTool("workspace_manage", "test write", nil, nil, func(context.Context, map[string]interface{}) (string, error) {
		effectCalls++
		return "wrote", nil
	})
	read := NewTool("workspace_read", "test read", nil, nil, func(context.Context, map[string]interface{}) (string, error) {
		readCalls++
		return "content", nil
	})
	s.AddTool(write)
	s.AddTool(read)

	// 工具集本身也不能包含副作用工具。
	planTools := s.subagentToolSet(subagent.TaskModePlan)
	if hasTool(planTools, "workspace_manage") || hasTool(planTools, "run_command") {
		t.Fatal("plan 工具集不应包含 workspace_manage / run_command")
	}
	if !hasTool(planTools, "workspace_read") {
		t.Fatal("plan 工具集应包含只读工具 workspace_read")
	}

	modelCalls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		modelCalls++
		if modelCalls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{
					callFor("workspace_manage", `{}`, "plan-write"),
					callFor("workspace_read", `{}`, "plan-read"),
				}},
			}}})
			return
		}
		completeText(w, "计划：先读后写")
	})

	req := subagentRequest("给个计划", "1")
	req.TaskMode = subagent.TaskModePlan
	res, err := s.runSubagentTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if effectCalls != 0 {
		t.Fatalf("plan 模式下副作用工具被调用 %d 次", effectCalls)
	}
	if readCalls != 1 {
		t.Fatalf("plan 模式下只读工具应执行 1 次, got %d", readCalls)
	}
	if !strings.Contains(res.Output, "计划") {
		t.Fatalf("plan 结果缺失: %q", res.Output)
	}

	// 执行器闸门单独验证：即使工具被硬塞进 ctx 工具集也会被拒绝。
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "plan"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModePlan)
	ctx = context.WithValue(ctx, toolSetKey{}, []Tool{write})
	ctx = context.WithValue(ctx, exactToolSetKey{}, true)
	result := s.executeTool(ctx, callFor("workspace_manage", `{}`, "direct-plan-write"))
	if effectCalls != 0 {
		t.Fatal("执行器闸门未拦住副作用工具")
	}
	if !strings.Contains(result, "规划模式") {
		t.Fatalf("拒绝原因必须说明 plan 模式: %q", result)
	}
}

// goal：完成判定在程序侧。模型第一轮就自称“已完成”，但验收命令失败，
// 必须继续迭代；只有程序侧检查通过才算完成。
func TestGoalCompletionIsJudgedByProgram(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)

	checks := 0
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			checks++
			if checks < 2 {
				return "FAIL: still broken", errors.New("exit status 1")
			}
			return "PASS: all good", nil
		}))

	modelCalls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		modelCalls++
		// 每一轮都只说“已完成”，不提供任何新的工具证据。
		completeText(w, "已完成")
	})

	req := subagentRequest("修好测试", "1")
	req.TaskMode = subagent.TaskModeGoal
	req.Goal = subagent.Goal{
		Criteria:      "测试必须通过",
		Checks:        []string{"go test ./..."},
		MaxIterations: 3,
		MaxTokens:     100000,
	}
	res, err := s.runSubagentTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != subagent.GoalSatisfied {
		t.Fatalf("verdict = %q (%s), want satisfied", res.Verdict, res.VerdictDetail)
	}
	if checks != 2 {
		t.Fatalf("验收命令执行 %d 次, want 2（第一轮失败后必须继续）", checks)
	}
	if modelCalls < 2 {
		t.Fatalf("模型自述完成就结束了任务，modelCalls=%d", modelCalls)
	}
	if !strings.Contains(res.VerdictDetail, "验收检查通过") {
		t.Fatalf("判定依据缺失: %q", res.VerdictDetail)
	}
}

func TestGoalWithoutChecksCannotBeDeclaredComplete(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	calls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls++
		completeText(w, "已完成")
	})
	req := subagentRequest("目标", "1")
	req.TaskMode = subagent.TaskModeGoal
	req.Goal = subagent.Goal{Criteria: "看起来对"}
	res, err := s.runSubagentTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != subagent.GoalUndetermined {
		t.Fatalf("无检查时 verdict = %q, want undetermined", res.Verdict)
	}
	if !strings.Contains(res.VerdictDetail, "无法判定") {
		t.Fatalf("必须如实说明无法判定: %q", res.VerdictDetail)
	}
	if calls != 0 {
		t.Fatalf("没有可执行检查时不应空跑模型, calls=%d", calls)
	}
}

func TestGoalBudgetStopsWithoutModelCalls(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	calls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls++
		completeText(w, "ok")
	})
	req := subagentRequest("目标", "1")
	req.TaskMode = subagent.TaskModeGoal
	req.Goal = subagent.Goal{Checks: []string{"echo ok"}, MaxTokens: 1}
	res, err := s.runSubagentTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != subagent.GoalUndetermined || !strings.Contains(res.VerdictDetail, "token 预算耗尽") {
		t.Fatalf("token 预算应先于模型调用生效: %q / %q", res.Verdict, res.VerdictDetail)
	}
	if calls != 0 {
		t.Fatalf("预算耗尽不应发起模型调用, calls=%d", calls)
	}
}

func TestGoalFailureIsReportedAsNotMet(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			return "FAIL: nope", errors.New("exit status 1")
		}))
	calls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls++
		completeText(w, "已完成")
	})
	req := subagentRequest("修好", "1")
	req.TaskMode = subagent.TaskModeGoal
	req.Goal = subagent.Goal{Checks: []string{"go test ./..."}, MaxIterations: 2}
	res, err := s.runSubagentTask(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != subagent.GoalFailed {
		t.Fatalf("verdict = %q, want failed", res.Verdict)
	}
	if !strings.Contains(res.Summary, "未达成") {
		t.Fatalf("摘要必须明确未达成: %q", res.Summary)
	}
	if calls != 2 {
		t.Fatalf("应在轮次上限内持续迭代, calls=%d", calls)
	}
}
