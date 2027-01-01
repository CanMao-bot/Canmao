package ai

import (
	"context"
	"log"
	"time"
)

// newProgressNoteTool 允许模型在动手前主动播一句“要做什么”。正文仍由程序
// 补上已用时间和进度前缀，模型的话最多 40 字，空转词会被删掉。
func (s *Service) newProgressNoteTool() Tool {
	t := NewTool("progress_note", "在长任务执行中播报一条真实进度。正文由程序补充已用时间，note 只能写一句不超过40字的补充说明；禁止“稍等/马上/应该很快”这类空话。群聊每轮最多1次，私聊最多3次；工具失败、超时、审批被拒时会自动播报，无需你再补。",
		map[string]*ToolParam{
			"note": {Type: "string", Description: "不超过40字的事实补充，例如“准备跑 go test 和 go vet”"},
		}, []string{"note"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			tracker := progressFrom(ctx)
			if tracker == nil {
				return "进度播报未启用或当前会话不支持", nil
			}
			sent, message := tracker.Note(ctx, strArg(args, "note"))
			if !sent {
				log.Printf("[ai] progress_note_suppressed reason=%s", message)
			}
			return message, nil
		})
	t.Risk = RiskLow
	t.Timeout = 15 * time.Second
	return t
}
