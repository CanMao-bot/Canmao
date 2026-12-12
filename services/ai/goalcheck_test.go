package ai

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gobot/core"
	"gobot/services/subagent"
)

// B23 ④：goal 模式下只有构建/编译类检查时，不许报“验收通过”。
// 真机证据：`crates/la-model/src/lib.rs` 只有 9 行 181 B，cargo build 对
// 空壳 crate 照样返回 0，子代理因此每轮都报完成。
func TestBuildOnlyGoalChecksAreTooLoose(t *testing.T) {
	s := securityFixture(t)
	checksRan := 0
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			checksRan++
			return "Finished dev profile [unoptimized] target(s) in 0.01s", nil
		}))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "补完 la-model"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModeGoal)

	verdict, detail := s.judgeGoal(ctx, subagent.Goal{Checks: []string{"cargo build -p la-model"}}, nil)
	if verdict != subagent.GoalUndetermined {
		t.Fatalf("只有构建检查必须判无法判定，got %v (%s)", verdict, detail)
	}
	if !strings.Contains(detail, "检查过松") || !strings.Contains(detail, "不足以证明完成") {
		t.Fatalf("结论必须写明检查过松: %q", detail)
	}
	if strings.Contains(detail, "验收检查通过") {
		t.Fatalf("不许报验收通过: %q", detail)
	}
	if checksRan != 1 {
		t.Fatalf("构建检查仍应实际执行一次, got %d", checksRan)
	}

	// 摘要面向推送标题，必须明确“无法判定”，不能让用户以为完成了。
	res := goalResult("自述已完成", verdict, detail)
	if !strings.Contains(res.Summary, "无法判定") {
		t.Fatalf("摘要必须写明无法判定: %q", res.Summary)
	}
}

// 正对照：同一套装置，加一条内容断言（符号/行数）后就不再是“过松”。
func TestBuildPlusContentAssertionIsAccepted(t *testing.T) {
	s := securityFixture(t)
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) { return "12", nil }))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "补完 la-model"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModeGoal)

	verdict, detail := s.judgeGoal(ctx, subagent.Goal{Checks: []string{
		"cargo build -p la-model",
		`wc -l crates/la-model/src/lib.rs`,
	}}, nil)
	if verdict != subagent.GoalSatisfied {
		t.Fatalf("带内容断言的验收应通过: %v (%s)", verdict, detail)
	}
	if !strings.Contains(detail, "验收检查通过") {
		t.Fatalf("判定依据缺失: %q", detail)
	}
}

// 构建失败仍然要判失败，而不是因为“检查过松”降级成无法判定。
func TestBuildOnlyCheckFailureStillFails(t *testing.T) {
	s := securityFixture(t)
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			return "error: expected `;`", errors.New("exit status 1")
		}))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "补完 la-model"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModeGoal)

	verdict, detail := s.judgeGoal(ctx, subagent.Goal{Checks: []string{"cargo build -p la-model"}}, nil)
	if verdict != subagent.GoalFailed {
		t.Fatalf("构建失败应判 failed, got %v (%s)", verdict, detail)
	}
	if !strings.Contains(detail, "验收检查失败") {
		t.Fatalf("结论必须说明失败: %q", detail)
	}
}

// 分类器：构建类命令与内容断言必须分得清。
func TestClassifyGoalCheck(t *testing.T) {
	cases := []struct {
		command string
		build   bool
	}{
		{"cargo build -p la-model", true},
		{"cargo check --workspace", true},
		{"go build ./...", true},
		{"npm run build", true},
		{"cmake --build build", true},
		{"dotnet build", true},
		{"cargo build -p la-model && grep -c 'pub fn' crates/la-model/src/lib.rs", false},
		{"cargo build 2>&1 | findstr error", false},
		{"wc -l crates/la-model/src/lib.rs", false},
		{"go test ./...", false},
		{"cargo test -p la-model", false},
		{"pwsh -File verify.ps1", false},
		{"Test-Path crates/la-model/src/lib.rs", false},
	}
	for _, tc := range cases {
		got := classifyGoalCheck(tc.command) == goalCheckBuild
		if got != tc.build {
			t.Fatalf("%q 分类 = 构建:%v, want %v", tc.command, got, tc.build)
		}
	}
	if !goalChecksOnlyBuild([]string{"cargo build", "go build ./..."}) {
		t.Fatal("全构建命令应判 onlyBuild")
	}
	if goalChecksOnlyBuild([]string{"cargo build", "wc -l x"}) {
		t.Fatal("带内容断言时不应判 onlyBuild")
	}
	if goalChecksOnlyBuild(nil) {
		t.Fatal("空检查不应判 onlyBuild（那是无检查，另有分支）")
	}
}
