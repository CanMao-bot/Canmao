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

// nudgeAckRunes 是单个汉字里属于「应答/催办」而不是新指令的常见语气字。
// 单字指令（查/看/修/跑/写/开/关…）不在表内，必须保留完整工具。
var nudgeAckRunes = map[rune]bool{
	'嗯': true, '哦': true, '噢': true, '啊': true, '呃': true, '额': true,
	'好': true, '行': true, '是': true, '对': true, '哈': true, '嘿': true,
	'喂': true, '在': true, '草': true, '急': true, '靠': true, '淦': true,
}

// isNudgeInput 判断这一轮是不是"催办/确认"。
//
// 条件：纯符号表情；或单字符选项应答（ASCII 字母/数字）；或常见应答单字。
// 不能把所有单字都当催办——用户发「查」是要求去查，不是「？」式催办。
func isNudgeInput(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if isSparseInput(trimmed) {
		return true
	}
	runes := []rune(trimmed)
	if len(runes) != 1 {
		return false
	}
	r := runes[0]
	if unicode.Is(unicode.Han, r) {
		return nudgeAckRunes[r]
	}
	// 单字母/单数字：选项确认（a/b/1/2…）。
	return r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsNumber(r))
}

// sparseTurnKey 标记"本轮输入只是标点/表情/催办确认"。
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
