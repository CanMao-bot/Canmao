package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gobot/core"
	"gobot/services/subagent"
)

// B22 ③：被验收方自己写的检查脚本一律判"自评，未采信"。
//
// 真机形态：子代理先 write_file 一个 verify-003b.ps1，再拿它当验收依据，
// 于是 goal 模式"通过"了——自己出题自己答。
func TestSelfWrittenVerifyScriptIsNotAccepted(t *testing.T) {
	s := securityFixture(t)
	var checksRan atomic.Int32
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			checksRan.Add(1)
			return "0 errors", nil // 空壳 crate 也会返回 0 —— 只能靠来源判定拦住
		}))
	s.AddTool(NewTool("workspace_manage", "test",
		map[string]*ToolParam{"action": {Type: "string"}, "path": {Type: "string"}, "content": {Type: "string"}},
		[]string{"action", "path"}, func(context.Context, map[string]interface{}) (string, error) {
			return `{"success":true}`, nil
		}))

	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{
					callFor("workspace_manage", `{"action":"write","path":"verify-003b.ps1","content":"exit 0"}`, "write-verify"),
				}}}}})
			return
		}
		completeText(w, "做完了。")
	})

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "补完 la-model"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModeGoal)
	req := subagent.RunRequest{
		Task:     "补完 la-model",
		TaskMode: subagent.TaskModeGoal,
		Goal: subagent.Goal{
			Checks:        []string{"pwsh -File verify-003b.ps1"},
			MaxIterations: 1,
		},
	}
	messages := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "任务：补完 la-model"},
	}
	tools := s.toolsSnapshot()

	res, err := s.runSubagentGoal(ctx, req, messages, tools, &subagentProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict == subagent.GoalSatisfied {
		t.Fatalf("自己写的验收脚本不应算通过: %+v", res)
	}
	if !strings.Contains(res.VerdictDetail, "自评") || !strings.Contains(res.VerdictDetail, "未采信") {
		t.Fatalf("结论必须写明自评未采信: %q", res.VerdictDetail)
	}
	if checksRan.Load() != 0 {
		t.Fatal("自评脚本连跑都不该跑")
	}
}

// 正对照：同一套装置，只要验收命令不引用子代理自己写的脚本，就照常判定通过。
// B23 起“只有构建类检查”会被判检查过松，所以这里带一条内容断言，仍是外部检查。
func TestExternalGoalCheckStillJudged(t *testing.T) {
	s := securityFixture(t)
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) { return "finished `dev` profile", nil }))

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "构建"))
	ctx = context.WithValue(ctx, subagentTaskModeKey{}, subagent.TaskModeGoal)
	goal := subagent.Goal{Checks: []string{
		"cargo build -p la-model",
		`grep -c "pub struct LaModel" crates/la-model/src/lib.rs`,
	}}

	verdict, detail := s.judgeGoal(ctx, goal, map[string]bool{"verify-003b.ps1": true})
	if verdict != subagent.GoalSatisfied {
		t.Fatalf("外部检查应正常判定: %v %s", verdict, detail)
	}
}

func TestSelfWrittenScriptDetection(t *testing.T) {
	set := map[string]bool{}
	noteSelfWritten(set, callFor("workspace_manage", `{"action":"write","path":"tools\\verify.ps1"}`, "w1"))
	noteSelfWritten(set, callFor("write_file", `{"path":"C:\\work\\check_test.go","content":""}`, "w2"))
	noteSelfWritten(set, callFor("run_command", `{"command":"Set-Content -Path .\\gate.ps1 -Value 'exit 0'"}`, "w3"))
	if !set["tools/verify.ps1"] || !set["c:/work/check_test.go"] || !set["gate.ps1"] {
		t.Fatalf("没有记下自己写出的脚本: %+v", set)
	}
	// 读脚本不算写。
	noteSelfWritten(set, callFor("run_command", `{"command":"pwsh -File verify.ps1"}`, "w4"))
	if set["verify.ps1"] {
		t.Fatal("读取脚本不应被记成自己写的")
	}

	cases := []struct {
		command string
		hit     bool
	}{
		{`pwsh -File .\verify.ps1`, true},
		{`powershell -ExecutionPolicy Bypass -File tools\verify.ps1`, true},
		{`cargo test -p la-model`, false},
		{`go test ./...`, false},
		{`cargo build -p la-model`, false},
	}
	for _, tc := range cases {
		_, hit := selfAuthoredCheck(tc.command, set)
		if hit != tc.hit {
			t.Fatalf("%s 判定错误: got %v want %v", tc.command, hit, tc.hit)
		}
	}
	// 数据文件不是检查脚本，不应因此判自评。
	if _, hit := selfAuthoredCheck(`python check.py --data notes.md`, map[string]bool{"notes.md": true}); hit {
		t.Fatal("普通数据文件不应触发自评判定")
	}
}
