package ai

import (
	"context"
	"strings"
	"unicode"
)

// B22 ②：符号消息的执行器侧闸门。
//
// 主人定过规矩：一个字回复 + 表情（「a」「？」「。」、送你一朵花）是催办或选项确认，
// 不是新指令。程序其实早就识别出来了（输入被标成 [用户发送了标点或符号消息，原文如下]），
// 但识别之后仍然照常跑完整 agent 循环——真机 run=89 就是「？」起了 20 步：
// cargo test、写脚本、连发 3 次 spawn_subagent（其中两次 goal 文本还完全一样）。
//
// 识别了不拦等于没识别，所以闸门放在执行器：这一轮只放行只读工具。

// isSparseInput 判断这条输入是否只有标点/表情、没有任何文字或数字。
func isSparseInput(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return false
		}
	}
	return true
}

// isNudgeInput 判断这一轮是不是"催办/确认"。
//
// 主人的原话是"一个字回复 + 表情（『a』『？』『。』、送你一朵花）是催办或选项确认"，
// 所以 gate 的条件比"纯符号"更宽一点：纯符号表情，或整条消息只有一个字。
// 注意它只用于执行器闸门，不用于给输入打标签——把一个 "a" 标成"标点或符号消息"
// 是错的说法。
func isNudgeInput(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if isSparseInput(trimmed) {
		return true
	}
	return len([]rune(trimmed)) == 1
}

// sparseTurnKey 标记"本轮输入只是标点/表情"。
type sparseTurnKey struct{}

func withSparseTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, sparseTurnKey{}, true)
}

func isSparseTurn(ctx context.Context) bool {
	on, _ := ctx.Value(sparseTurnKey{}).(bool)
	return on
}

// sparseTurnToolAllowed 是符号消息那一轮的白名单：
//
//   - 只读工具复用 B18 的 ToolHasNoSideEffects（白名单，不是黑名单）；
//   - check_subagent 单独放行：催办的正确回应是"汇报在办任务进度"，而它是只读的。
//
// 其余（run_command / write_file / spawn_subagent / qq_send_message …）一律拒绝。
func sparseTurnToolAllowed(name string) bool {
	if name == "check_subagent" {
		return true
	}
	return ToolHasNoSideEffects(name)
}
