package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gobot/core"
	"gobot/services/subagent"
)

// subagentDepthKey 记录当前执行体所在层级：主会话没有该键（按 0 处理），
// 子代理运行时写入自己的 depth。spawn 工具据此拒绝“子代理再开子代理”。
type subagentDepthKey struct{}

// subagentAllowedTools 是子代理能看到的全部工具。刻意按“能力”白名单列名，
// 而不是按危险词黑名单：新增的群/消息/审批工具默认不会漏给子代理。
//
//   - 只读检索：workspace_info/list/read/rg、web_search、fetch_url
//   - 工作区内读写：workspace_manage
//   - 命令：run_command（仍走既有白名单与审批，不绕过）
//
// 明确不包含：任何消息发送、群管理、审批、权限、删除、定时任务、跨会话历史、
// opencode 外部进程，以及 spawn_subagent 自身。
var subagentAllowedTools = map[string]bool{
	"workspace_info":   true,
	"workspace_list":   true,
	"workspace_read":   true,
	"workspace_manage": true,
	"workspace_rg":     true,
	"web_search":       true,
	"fetch_url":        true,
	"run_command":      true,
}

func subagentToolAllowed(name string) bool { return subagentAllowedTools[name] }

// subagentToolSet 返回按白名单过滤后的工具集。它从当前注册表快照里取，
// 因此插件/工作区工具是否可用与主会话一致；未注册的白名单工具不会凭空出现。
func (s *Service) subagentToolSet() []Tool {
	all := s.toolsSnapshot()
	out := make([]Tool, 0, len(all))
	for _, t := range all {
		if subagentToolAllowed(t.Function.Name) {
			out = append(out, t)
		}
	}
	return out
}

// RunSubagents 启动子代理调度循环；由 main 通过 bot.GoBackground 挂进进程生命周期。
func (s *Service) RunSubagents(lifetime context.Context) {
	if s == nil || s.subagents == nil {
		return
	}
	s.subagents.Run(lifetime)
}

// subagentRunner 把 subagent.Runner 适配到 ai 的独立 agent 循环。
type subagentRunner struct{ svc *Service }

func (r subagentRunner) Run(ctx context.Context, req subagent.RunRequest) (subagent.RunResult, error) {
	if r.svc == nil {
		return subagent.RunResult{}, fmt.Errorf("AI 服务未初始化")
	}
	return r.svc.runSubagentTask(ctx, req)
}

// runSubagentTask 是子代理的独立 agent 循环。
//
// 上下文隔离是硬约束：messages 只有 system + 一条 user（任务+显式摘要），
// 绝不把主会话历史、记忆召回、环境注入塞进来。
func (s *Service) runSubagentTask(ctx context.Context, req subagent.RunRequest) (subagent.RunResult, error) {
	ev := &core.Event{Type: "message", DetailType: "private", UserID: req.ActorID}
	if req.Scope.Kind == "group" {
		ev.DetailType = "group"
		ev.GroupID = req.Scope.GroupID
	}
	if ev.UserID == "" {
		return subagent.RunResult{}, fmt.Errorf("缺少发起人身份，无法校验工具权限")
	}
	ctx = core.WithEvent(ctx, ev)
	id, sessionMode := s.usageScope(ctx)
	ctx = WithSessionMode(core.WithUsageSession(ctx, id), sessionMode)
	ctx = context.WithValue(ctx, groupAIGuardKey{}, ev.IsGroup())
	ctx = context.WithValue(ctx, subagentDepthKey{}, req.Depth)

	tools := s.subagentToolSet()
	// 精确工具集：连常驻的 qq_send_message 也不能混进来。
	ctx = context.WithValue(ctx, toolSetKey{}, tools)
	ctx = context.WithValue(ctx, exactToolSetKey{}, true)

	messages := []Message{
		{Role: "system", Content: subagentSystemPrompt},
		{Role: "user", Content: subagentUserPrompt(req.Task, req.Summary)},
	}
	maxIter := s.cfg.AI.MaxIterations
	if maxIter <= 0 {
		maxIter = 8
	}
	totalCalls := 0
	for i := 0; i < maxIter; i++ {
		if err := ctx.Err(); err != nil {
			return subagent.RunResult{}, err
		}
		msg, err := s.client.Complete(ctx, messages, tools)
		if err != nil {
			return subagent.RunResult{}, err
		}
		if len(msg.ToolCalls) == 0 {
			return subagentResult(msg.TextContent()), nil
		}
		messages = append(messages, *msg)
		for _, tc := range msg.ToolCalls {
			totalCalls++
			if totalCalls > maxIter*8 {
				return subagent.RunResult{}, fmt.Errorf("子代理工具调用数超过预算(%d)", maxIter*8)
			}
			var result string
			if !subagentToolAllowed(tc.Function.Name) {
				// 模型硬要调用白名单外工具时明确拒绝，并把拒绝原因回给它自己收尾。
				result = "子代理不允许使用该工具: " + tc.Function.Name
			} else {
				result = s.executeTool(ctx, tc)
			}
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    truncateRunes(result, s.cfg.AI.ToolResultMax),
			})
		}
	}

	// 轮数用尽：再给一次不带工具的收尾机会，避免把中间过程当结论。
	messages = append(messages, NewTextMessage("system",
		"工具轮数已用尽，请根据已有结果输出最终结论；不要声称未执行的操作已经完成。"))
	msg, err := s.client.Complete(ctx, messages, nil)
	if err != nil {
		return subagent.RunResult{}, err
	}
	if len(msg.ToolCalls) > 0 {
		return subagent.RunResult{}, fmt.Errorf("子代理达到最大工具轮数(%d)", maxIter)
	}
	return subagentResult(msg.TextContent()), nil
}

func subagentResult(text string) subagent.RunResult {
	text = strings.TrimSpace(text)
	summary := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#-*> "))
		if line != "" {
			summary = truncateRunes(line, 300)
			break
		}
	}
	if summary == "" {
		summary = truncateRunes(text, 300)
	}
	return subagent.RunResult{Summary: summary, Output: text}
}

const subagentSystemPrompt = `你是主 AI 的内部子代理，在独立上下文里执行一个具体任务。

规则：
1. 你看不到主会话历史；只根据用户消息里的任务描述与摘要工作，不要猜测主会话内容。
2. 只能用提供的工具；它们仅限工作区读写、只读检索、网页搜索/抓取和受审批约束的命令。
3. 你不能发消息、做群管理、审批、改权限、删除数据，也不能再启动子代理。
4. 不要向用户提问或请求确认；信息不足时基于现有材料给出最稳妥的结果，并说明缺口。
5. 完成后直接输出最终结论：先给一句话结论，再给关键证据/文件路径。不要复述过程。`

func subagentUserPrompt(task, summary string) string {
	var b strings.Builder
	b.WriteString("任务：\n")
	b.WriteString(strings.TrimSpace(task))
	if strings.TrimSpace(summary) != "" {
		b.WriteString("\n\n必要摘要（由调用方显式提供，不是完整会话历史）：\n")
		b.WriteString(strings.TrimSpace(summary))
	}
	return b.String()
}

// registerSubagentTools 注册三个控制面工具。
func (s *Service) registerSubagentTools() {
	spawn := NewTool("spawn_subagent",
		"把一个耗时任务（构建/测试/长分析/大量文件检索）交给独立上下文的内部子代理执行，主对话不等待。background=true 时立即返回 task_id：必须马上告诉用户“在办了”，不要等结果；完成后结果会主动推送，推送失败会写进当前会话的记忆层。子代理看不到主会话历史，只能拿到 task 与 summary，工具为只读检索/工作区读写/受审批约束的命令。",
		map[string]*ToolParam{
			"task":        {Type: "string", Description: "要执行的任务描述，写清目标、范围与验收标准"},
			"summary":     {Type: "string", Description: "可选，必要背景摘要。不要粘贴整段会话历史"},
			"mode":        {Type: "string", Description: "general（默认）或 build；build 类全局串行，避免构建把机器打满", Enum: []string{"general", "build"}},
			"background":  {Type: "boolean", Description: "true（默认）立即返回 task_id；false 最多等 90 秒，超时自动转后台"},
			"timeout_sec": {Type: "integer", Description: "可选，任务硬超时秒数，默认 900（15 分钟）"},
		}, []string{"task"}, s.spawnSubagentCallback)
	spawn.Risk = RiskLow
	spawn.Timeout = 2 * time.Minute
	s.tools = append(s.tools, spawn)

	check := NewTool("check_subagent",
		"查询内部子代理任务的状态、结论摘要与产出文件路径。不会重复执行任务。",
		map[string]*ToolParam{
			"task_id": {Type: "string", Description: "spawn_subagent 返回的 task_id"},
		}, []string{"task_id"}, s.checkSubagentCallback)
	check.Risk = RiskLow
	check.Timeout = 15 * time.Second
	s.tools = append(s.tools, check)

	cancel := NewTool("cancel_subagent",
		"取消一个内部子代理任务；会真正中断底层执行。已完成的任务不受影响。",
		map[string]*ToolParam{
			"task_id": {Type: "string", Description: "spawn_subagent 返回的 task_id"},
		}, []string{"task_id"}, s.cancelSubagentCallback)
	cancel.Risk = RiskLow
	cancel.Timeout = 15 * time.Second
	s.tools = append(s.tools, cancel)
}

func (s *Service) spawnSubagentCallback(ctx context.Context, args map[string]interface{}) (string, error) {
	if s.subagents == nil {
		return "子代理服务未初始化", nil
	}
	taskText := strArg(args, "task")
	if taskText == "" {
		return "task 不能为空", nil
	}
	ev := core.EventFrom(ctx)
	if ev == nil || ev.UserID == "" {
		return "无法确认发起人身份，拒绝启动子代理", nil
	}
	depth, _ := ctx.Value(subagentDepthKey{}).(int)
	mode := subagent.Mode(strings.TrimSpace(strArg(args, "mode")))
	if mode == "" {
		mode = subagent.ModeGeneral
	}
	background := true
	if v, ok := args["background"].(bool); ok {
		background = v
	}
	timeout := time.Duration(intArg(args, "timeout_sec")) * time.Second
	scope, gid, uid := s.sessionScope(ev)
	spec := subagent.Spec{
		Task:    taskText,
		Mode:    mode,
		Summary: strArg(args, "summary"),
		Scope:   subagent.Scope{Kind: scope, GroupID: gid, UserID: uid},
		ActorID: ev.UserID,
		Timeout: timeout,
		Notify:  background,
	}
	task, err := s.subagents.Spawn(spec, depth)
	if err != nil {
		switch {
		case errors.Is(err, subagent.ErrDepthLimit):
			return "已拒绝：子代理不能再启动子代理（嵌套深度已达上限）。请直接在当前任务里完成。", nil
		case errors.Is(err, subagent.ErrQueueFull):
			return "子代理队列已满，请稍后再试；不要反复重试。", nil
		case errors.Is(err, subagent.ErrNotRunning):
			return "子代理服务未启动（配置或进程生命周期未挂载）。", nil
		default:
			return "启动子代理失败: " + err.Error(), nil
		}
	}
	if background {
		return fmt.Sprintf("已受理，正在后台执行。task_id=%s 当前状态=%s\n现在请立刻回复用户“在办了”，不要等待结果；完成后会单独推送，推送失败也会写进当前会话记忆层。", task.ID, task.Status), nil
	}

	done, ok := s.subagents.Wait(ctx, task.ID, 90*time.Second)
	if ok {
		return formatSubagentTask(done, 4000), nil
	}
	// 90 秒没等到：转后台，并确保结果一定会回投。
	done, finished := s.subagents.EnableDelivery(task.ID)
	if finished {
		return formatSubagentTask(done, 4000), nil
	}
	return fmt.Sprintf("已等待 90 秒仍未完成，已自动转为后台执行。task_id=%s 当前状态=%s。请先告诉用户在办了，结果稍后推送。",
		done.ID, done.Status), nil
}

func (s *Service) checkSubagentCallback(ctx context.Context, args map[string]interface{}) (string, error) {
	if s.subagents == nil {
		return "子代理服务未初始化", nil
	}
	id := strArg(args, "task_id")
	if id == "" {
		return "task_id 不能为空", nil
	}
	task, err := s.subagents.Check(id)
	if err != nil {
		if errors.Is(err, subagent.ErrNotFound) {
			return "找不到该子代理任务: " + id, nil
		}
		return "查询失败: " + err.Error(), nil
	}
	text := formatSubagentTask(task, 2000)
	if task.Status == subagent.StatusQueued || task.Status == subagent.StatusRunning {
		text += "\n任务尚未结束；不要重复启动同一任务。"
	}
	return text, nil
}

func (s *Service) cancelSubagentCallback(ctx context.Context, args map[string]interface{}) (string, error) {
	if s.subagents == nil {
		return "子代理服务未初始化", nil
	}
	id := strArg(args, "task_id")
	if id == "" {
		return "task_id 不能为空", nil
	}
	task, err := s.subagents.Cancel(ctx, id)
	if err != nil {
		if errors.Is(err, subagent.ErrNotFound) {
			return "找不到该子代理任务: " + id, nil
		}
		return "取消请求已发出，但未确认退出: " + err.Error() + "\n当前状态: " + task.Brief(), nil
	}
	if task.Status.Terminal() && task.Status != subagent.StatusCanceled {
		return "任务已经结束，无需取消。\n" + formatSubagentTask(task, 1000), nil
	}
	return "已取消并确认底层退出。\n" + formatSubagentTask(task, 1000), nil
}

func formatSubagentTask(t subagent.Task, maxOutput int) string {
	label := "完成"
	switch t.Status {
	case subagent.StatusFailed:
		label = "失败"
	case subagent.StatusTimeout:
		label = "超时"
	case subagent.StatusCanceled:
		label = "已取消"
	case subagent.StatusQueued:
		label = "排队中"
	case subagent.StatusRunning:
		label = "执行中"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "子代理任务 %s：%s", t.ID, label)
	if t.Mode != "" {
		fmt.Fprintf(&b, "（mode=%s）", t.Mode)
	}
	if t.Task != "" {
		b.WriteString("\n任务: " + truncateRunes(t.Task, 300))
	}
	if t.Summary != "" {
		b.WriteString("\n结论: " + truncateRunes(t.Summary, 600))
	}
	if t.Error != "" {
		b.WriteString("\n错误: " + truncateRunes(t.Error, 600))
	}
	if t.Output != "" && t.Status == subagent.StatusSucceeded {
		b.WriteString("\n输出:\n" + truncateRunes(t.Output, maxOutput))
	}
	if len(t.Files) > 0 {
		b.WriteString("\n产出文件: " + strings.Join(t.Files, ", "))
	}
	if t.Delivery.FallbackPath != "" {
		b.WriteString("\n推送失败，结论已写入记忆层: " + t.Delivery.FallbackPath)
	}
	return b.String()
}

func intArg(args map[string]interface{}, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}
