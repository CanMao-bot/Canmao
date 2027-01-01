package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gobot/core"
)

// B22 ②：符号消息那一轮只允许只读工具。
//
// 真机 run=89「？」起了 20 步（cargo test、写脚本、连发 3 次 spawn_subagent）。
// 这里直接断言执行器闸门：有副作用的工具一律不执行。
func TestSparseTurnOnlyAllowsReadOnlyTools(t *testing.T) {
	s := securityFixture(t)
	var effects atomic.Int32
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			effects.Add(1)
			return "ran", nil
		}))
	s.AddTool(NewTool("write_file", "test", map[string]*ToolParam{"path": {Type: "string"}, "content": {Type: "string"}},
		[]string{"path", "content"}, func(context.Context, map[string]interface{}) (string, error) {
			effects.Add(1)
			return "written", nil
		}))
	read := 0
	s.AddTool(NewTool("workspace_read", "test", map[string]*ToolParam{"path": {Type: "string"}}, []string{"path"},
		func(context.Context, map[string]interface{}) (string, error) {
			read++
			return "content", nil
		}))

	ctx := withSparseTurn(core.WithEvent(context.Background(), securityEvent("1", "", "？")))
	for _, call := range []ToolCall{
		callFor("run_command", `{"command":"cargo test"}`, "s-cmd"),
		callFor("write_file", `{"path":"verify.ps1","content":"x"}`, "s-write"),
		callFor("spawn_subagent", `{"task":"继续构建"}`, "s-spawn"),
	} {
		out := s.executeTool(ctx, call)
		if !strings.Contains(out, "已拒绝") {
			t.Fatalf("%s 应被闸门拒绝: %q", call.Function.Name, out)
		}
	}
	if effects.Load() != 0 {
		t.Fatalf("符号消息那一轮执行了 %d 次副作用工具", effects.Load())
	}
	if stats := s.subagents.Stats(); stats.Submitted != 0 {
		t.Fatalf("符号消息那一轮仍派发了子代理: %+v", stats)
	}

	// 只读工具仍然可用。
	if out := s.executeTool(ctx, callFor("workspace_read", `{"path":"notes.md"}`, "s-read")); out != "content" {
		t.Fatalf("只读工具应放行: %q", out)
	}
	if read != 1 {
		t.Fatalf("只读工具应执行一次，实际 %d", read)
	}
	// check_subagent 单独放行：催办的正确回应就是汇报在办任务进度。
	if !sparseTurnToolAllowed("check_subagent") {
		t.Fatal("check_subagent 应放行")
	}
	if sparseTurnToolAllowed("qq_send_message") {
		t.Fatal("qq_send_message 不应在符号消息那一轮放行")
	}
}

// 端到端：真实的 "？" 输入必须把闸门打开（证明标记不是死代码），
// 并且模型即使想干活也只拿到拒绝结果。
func TestNudgeInputReachesExecutorGate(t *testing.T) {
	for _, input := range []string{"？", "🤔", "。", "a"} {
		t.Run(input, func(t *testing.T) {
			s := securityFixture(t)
			var effects atomic.Int32
			s.AddTool(NewTool("write_file", "test", map[string]*ToolParam{"path": {Type: "string"}, "content": {Type: "string"}},
				[]string{"path", "content"}, func(context.Context, map[string]interface{}) (string, error) {
					effects.Add(1)
					return "written", nil
				}))

			var calls atomic.Int32
			installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
						"message": Message{Role: "assistant", ToolCalls: []ToolCall{
							callFor("write_file", `{"path":"verify.ps1","content":"x"}`, "nudge-write"),
						}}}}})
					return
				}
				completeText(w, "还在跑，我盯着。")
			})

			if !s.Handle(context.Background(), s.bot, securityEvent("1", "", input)) {
				t.Fatal("未处理该消息")
			}
			if effects.Load() != 0 {
				t.Fatalf("输入 %q 仍执行了副作用工具", input)
			}
		})
	}
}

// 多字输入不能被误判成催办，否则正常任务会被降级成只读。
// 单字中文指令（查/看/修/跑…）同样必须保留完整工具；只有应答语气字才算催办。
func TestOrdinaryInputKeepsFullToolSet(t *testing.T) {
	for _, text := range []string{"帮我把构建跑一遍", "a b", "1+1?", "你好？", "查", "看", "修", "跑", "写", "开", "关", "停", "发", "删"} {
		if isNudgeInput(text) {
			t.Fatalf("普通输入被误判为催办: %q", text)
		}
	}
	for _, text := range []string{"？", "🤔", "。", "a", "1", "👍", "嗯", "哦", "好", "行"} {
		if !isNudgeInput(text) {
			t.Fatalf("催办输入没有被识别: %q", text)
		}
	}
}

// 真机回归：用户发「查」是要求去查，不是催办；不能把工具锁成只读。
func TestSingleCharChineseInstructionKeepsFullTools(t *testing.T) {
	s := securityFixture(t)
	var effects atomic.Int32
	s.AddTool(NewTool("write_file", "test", map[string]*ToolParam{"path": {Type: "string"}, "content": {Type: "string"}},
		[]string{"path", "content"}, func(context.Context, map[string]interface{}) (string, error) {
			effects.Add(1)
			return "written", nil
		}))
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{
					callFor("write_file", `{"path":"check.ps1","content":"x"}`, "single-char-write"),
				}}}}})
			return
		}
		completeText(w, "查完了")
	})
	if !s.Handle(context.Background(), s.bot, securityEvent("1", "", "查")) {
		t.Fatal("未处理该消息")
	}
	if effects.Load() != 1 {
		t.Fatalf("单字指令「查」的写操作被误拦，effects=%d", effects.Load())
	}
}
