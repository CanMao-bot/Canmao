package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gobot/core"
	"gobot/services/subagent"
	"gobot/store/session"
)

type runContextKey struct{}
type toolSetKey struct{}
type exactToolSetKey struct{}

func (s *Service) requestTools(ctx context.Context) []Tool {
	if tools, ok := ctx.Value(toolSetKey{}).([]Tool); ok {
		// 子代理使用精确工具集：连常驻的 qq_send_message 也不能偷偷混进来。
		if exact, _ := ctx.Value(exactToolSetKey{}).(bool); exact {
			return tools
		}
		return s.withResidentTools(tools)
	}
	return s.toolsSnapshot()
}

// finalTools is the tool set for the "budget exhausted" final model call. An
// exact request set must stay exact there too; otherwise a non-announced hook
// could regain qq_send_message through the resident list.
func (s *Service) finalTools(ctx context.Context) []Tool {
	if tools, ok := ctx.Value(toolSetKey{}).([]Tool); ok {
		if exact, _ := ctx.Value(exactToolSetKey{}).(bool); exact {
			return tools
		}
	}
	return s.residentTools
}

func (s *Service) runTrace(id int64) string {
	steps, err := s.session.Steps(id)
	if err != nil {
		log.Printf("[ai] 读取执行记录: %v", err)
		return "[执行记录读取失败，请勿盲目重试]"
	}
	if len(steps) == 0 {
		return ""
	}
	trace := "[本轮工具执行记录]\n"
	for _, step := range steps {
		trace += fmt.Sprintf("%s [%s]: %s\n", step.Name, step.Status, truncateRunes(step.Result, 500))
	}
	return truncateRunes(trace, 4000)
}

// runStepSummary 给用户看的中断说明。它只报告“执行了几步/完成了几步”,
// 绝不包含工具名、状态串或工具返回原文——那些内容留在 agent_steps 里供排查。
func (s *Service) runStepSummary(id int64) string {
	steps, err := s.session.Steps(id)
	if err != nil || len(steps) == 0 {
		return ""
	}
	done := 0
	for _, step := range steps {
		if step.Status == "succeeded" {
			done++
		}
	}
	if done == 0 {
		return fmt.Sprintf("本轮已执行 %d 个操作。", len(steps))
	}
	return fmt.Sprintf("本轮已执行 %d 个操作，其中 %d 个已完成。", len(steps), done)
}

// 风险下限在执行边界硬编码，不能被插件元数据或提示词降低。
func riskForTool(t Tool) RiskLevel {
	risk := t.Risk
	if risk == RiskUnspecified {
		risk = RiskMedium
	}
	if risk < RiskLow || risk > RiskCritical {
		risk = RiskCritical
	}
	switch t.Function.Name {
	case "group_ban", "group_kick", "group_set_card", "group_set_name", "run_command", "opencode_task", "desktop_screenshot":
		if risk < RiskHigh {
			risk = RiskHigh
		}
	case "write_file":
		risk = RiskCritical
	case "workspace_manage":
		if risk < RiskMedium {
			risk = RiskMedium
		}
	case "skill_workshop", "skill_cloud":
		if risk < RiskLow {
			risk = RiskLow
		}
	}
	return risk
}

func riskForToolCall(t Tool, args map[string]interface{}) (RiskLevel, string) {
	risk, key := riskForTool(t), t.Function.Name
	if key == "qq_call_api" {
		action, _, err := qqCallArgs(args)
		if err != nil {
			return RiskCritical, "qq_call_api/invalid"
		}
		if floor := riskForQQAction(action); risk < floor {
			risk = floor
		}
		key += "/" + action
	}
	if key == "browser" {
		action, _ := args["action"].(string)
		steps, _ := args["steps"].([]interface{})
		if action == "exec" || len(steps) > 0 {
			if risk < RiskMedium {
				risk = RiskMedium
			}
			key += "/interact"
		}
	}
	switch key {
	case "skill_workshop":
		action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
		if action == "" {
			action = "list"
		}
		key += "/" + action
		switch action {
		case "list", "view", "history":
		default:
			if risk < RiskHigh {
				risk = RiskHigh
			}
		}
	case "skill_cloud":
		action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
		if action == "" {
			action = "search"
		}
		key += "/" + action
		switch action {
		case "search", "inspect":
		default:
			if risk < RiskHigh {
				risk = RiskHigh
			}
		}
	}
	return risk, key
}

type localSchemaLoader struct{}

func (localSchemaLoader) Load(url string) (interface{}, error) {
	return nil, fmt.Errorf("工具 Schema 不允许外部引用: %s", url)
}

func validateArguments(t Tool, raw string) (map[string]interface{}, error) {
	var args map[string]interface{}
	decode := json.Unmarshal
	if t.Function.Name == "qq_call_api" || isQQOutputTool(t.Function.Name) {
		decode = decodeQQJSON
	}
	if err := decode([]byte(raw), &args); err != nil {
		return nil, fmt.Errorf("参数必须是 JSON 对象: %w", err)
	}
	if args == nil {
		return nil, fmt.Errorf("参数必须是 JSON 对象，不能为 null")
	}
	data, err := json.Marshal(t.Function.Parameters)
	if err != nil {
		return nil, err
	}
	var schema interface{}
	if err = json.Unmarshal(data, &schema); err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(localSchemaLoader{})
	const uri = "urn:canmao:tool-arguments"
	if err = c.AddResource(uri, schema); err != nil {
		return nil, err
	}
	compiled, err := c.Compile(uri)
	if err != nil {
		return nil, fmt.Errorf("工具参数 Schema 无效: %w", err)
	}
	if err = compiled.Validate(args); err != nil {
		return nil, err
	}
	return args, nil
}

func (s *Service) authorizeTool(ctx context.Context, t Tool, args map[string]interface{}) error {
	if err := s.checkRunGroupAI(ctx); err != nil {
		return err
	}
	ev := core.EventFrom(ctx)
	if ev == nil || ev.UserID == "" {
		return errNoEvent
	}
	privileged := s.levelOf(s.bot, ev, s.bot.Cfg.Bot.MasterID == ev.UserID) >= levelSuper
	if gid := strArg(args, "group_id"); gid != "" && (!ev.IsGroup() || gid != ev.GroupID) && !privileged {
		return errNoPermission("不能跨会话访问其他群")
	}
	if t.Function.Name == "qq_call_api" {
		if err := s.authorizeQQCall(ctx, args); err != nil {
			return err
		}
	}
	if isQQOutputTool(t.Function.Name) {
		if err := s.authorizeQQMessage(ctx, args); err != nil {
			return err
		}
	}
	if t.Authorize != nil {
		return t.Authorize(ctx, args)
	}
	return nil
}

func (s *Service) executeTool(ctx context.Context, tc ToolCall) (result string) {
	status := "failed"
	var step *session.Step
	defer func() {
		if r := recover(); r != nil {
			result = fmt.Sprintf("工具执行异常，已隔离: %v", r)
			status = "failed"
			log.Printf("[ai] 工具 %s panic: %v", tc.Function.Name, r)
		}
		if step != nil {
			// 边界②：agent_steps.result 落库之前必须清洗。把脱敏放在这里而不是
			// 调用方，是因为任何调用方（主循环、子代理、goal 验收）都会经过本函数。
			result = redactForStore(result)
			if err := s.session.UpdateStep(step.ID, status, result); err != nil {
				log.Printf("[ai] 保存工具结果失败: %v", err)
				result += "\n执行记录保存失败，请勿自动重试该操作"
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return "请求已取消: " + err.Error()
	}
	var selected *Tool
	for _, t := range s.requestTools(ctx) {
		if t.Function.Name == tc.Function.Name {
			copy := t
			selected = &copy
			break
		}
	}
	if selected == nil {
		return "未知工具: " + tc.Function.Name
	}
	t := *selected
	if t.Callback == nil {
		return "工具已注册但无回调"
	}
	args, err := validateArguments(t, tc.Function.Arguments)
	if err != nil {
		return toolArgErrorPrefix + err.Error()
	}
	// plan 模式是硬闸门：只读白名单之外的工具一律拒绝，不进入审批、
	// 不执行回调。提示词只是说明，真正的边界在这里。
	if subagentTaskModeFromContext(ctx) == subagent.TaskModePlan && !ToolHasNoSideEffects(t.Function.Name) {
		status = "rejected"
		return "规划模式(plan)只允许只读工具，已拒绝执行: " + t.Function.Name
	}
	// 符号消息（「？」「🤔」「。」这类催办/确认）那一轮只允许只读工具。
	// 输入侧已经把它标成 [用户发送了标点或符号消息…]，但识别不等于拦住：
	// 真机 run=89 就是「？」起了 20 步（cargo test、写脚本、连发 spawn）。
	if isSparseTurn(ctx) && !sparseTurnToolAllowed(t.Function.Name) {
		status = "rejected"
		log.Printf("[ai] sparse_turn decision=blocked tool=%s", t.Function.Name)
		return "本轮输入是标点/表情（催办或确认），不开启新工作，已拒绝: " + t.Function.Name +
			"。请用 check_subagent 查看在办任务进度并简短汇报；需要新任务时等用户明确指令。"
	}
	if err = s.authorizeTool(ctx, t, args); err != nil {
		return toolNoPermissionPrefix + err.Error()
	}
	if run, ok := ctx.Value(runContextKey{}).(*session.Run); ok {
		if tc.ID == "" {
			return "工具调用缺少 ID"
		}
		var existing bool
		// 参数也要清洗后落库：write_file 的 content 里可能带着从别处复制的密钥。
		step, existing, err = s.session.BeginStep(run.ID, tc.ID, tc.Function.Name, redactForStore(tc.Function.Arguments))
		if err != nil {
			return "记录工具调用失败: " + err.Error()
		}
		if existing {
			old := step
			step = nil
			if old.Status == "succeeded" || old.Status == "failed" || old.Status == "rejected" {
				return old.Result
			}
			return "该调用已开始但结果尚不确定，不能重复执行"
		}
	}
	// 敏感路径默认拒绝：独立于审批体系（审批可以被"以后都允许"永久放行），
	// 放在执行记录建立之后，让拒绝本身也留在 trace 里。
	if ok, message := s.sensitivePathDecision(t, args); !ok {
		status = "rejected"
		return message
	}
	update := func(state string) error {
		if step == nil {
			return nil
		}
		return s.session.UpdateStep(step.ID, state, "")
	}
	ev := core.EventFrom(ctx)
	// Only the transport-authenticated requester can receive the owner exemption.
	// Keep validation, authorization, run records, and duplicate protection above.
	ownerExempt := ev != nil && ev.UserID != "" && s.bot.Cfg.Bot.MasterID == ev.UserID
	if !ownerExempt && ev != nil && s.cfg.Privilege.OwnerExemptApproval {
		// 配置项默认 false; 打开后群主/超管与主人一样免人工审批。
		ownerExempt = s.levelOf(s.bot, ev, false) >= levelSuper
	}
	risk, approvalKey := riskForToolCall(t, args)
	if isQQOutputTool(t.Function.Name) {
		target, _ := qqMessageTargetFor(ev, args) // Already validated by authorizeTool.
		if !target.isCurrent(ev) {
			if risk < RiskMedium {
				risk = RiskMedium
			}
			if target.groupID != "" {
				approvalKey += "/group/" + target.groupID
			} else {
				approvalKey += "/private/" + target.userID
			}
		}
	}
	commandApproved := false
	if !ownerExempt && t.Function.Name == "run_command" && s.cfg.AI.CommandReview == "ai" {
		if err = update("reviewing_command"); err != nil {
			return "命令审核状态保存失败: " + err.Error()
		}
		decision, reviewErr := s.reviewCommand(ctx, args)
		if reviewErr != nil {
			if ctx.Err() != nil {
				return "请求已取消: " + ctx.Err().Error()
			}
			// An unavailable or invalid reviewer never silently grants execution.
			// Also ignore old permanent grants when falling back to manual review.
			log.Printf("[ai] command_review decision=manual_fallback")
		} else if decision.Decision == "deny" {
			status = "rejected"
			return "AI 安全审核拒绝执行命令: " + decision.Reason
		} else {
			commandApproved = true
		}
	}
	manualFallback := t.Function.Name == "run_command" && s.cfg.AI.CommandReview == "ai" && !commandApproved
	if !ownerExempt && risk > RiskLow && !commandApproved && (manualFallback || !s.approvals.IsAllowedFor(ev, approvalKey, risk)) {
		if err = update("awaiting_approval"); err != nil {
			return "审批状态保存失败: " + err.Error()
		}
		res, err := s.approvals.Request(ctx, ev, approvalKey, args, risk)
		if err != nil {
			return toolApprovalErrorPrefix + err.Error()
		}
		if !res.Approved {
			status = "rejected"
			return toolDeniedPrefix + res.Reason
		}
	}
	if ownerExempt && risk > RiskLow {
		log.Printf("[ai] tool_review decision=owner_exempt name=%s", t.Function.Name)
	}
	if err = ctx.Err(); err != nil {
		return "请求已取消: " + err.Error()
	}
	if err = s.authorizeTool(ctx, t, args); err != nil {
		status = "rejected"
		return toolCanceledPrefix + err.Error()
	}
	if err = update("executing"); err != nil {
		return "执行状态保存失败: " + err.Error()
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	// 转后台后所有权交给后台任务，不能在 executeTool 返回时取消它。
	handedOff := false
	defer func() {
		if !handedOff {
			cancel()
		}
	}()
	started := time.Now()
	var toolErr error
	defer func() {
		reason := toolFailureReason(toolErr)
		log.Print(toolTimingLine(t.Function.Name, time.Since(started).Milliseconds(), status, reason))
	}()

	if s.canAutoBackground(ctx, t.Function.Name) {
		// 长工具先跑在独立 goroutine 里，最多等阈值；到点立刻把句柄交回
		// 模型循环，而不是让整轮对话被一条 60 秒命令卡住。
		threshold := time.Duration(s.autoBackgroundSeconds()) * time.Second
		done := make(chan toolExecOutcome, 1)
		go func() {
			out := toolExecOutcome{}
			defer func() {
				if r := recover(); r != nil {
					out = toolExecOutcome{err: fmt.Errorf("工具执行异常，已隔离: %v", r)}
				}
				done <- out
			}()
			out.result, out.err = t.Callback(toolCtx, args)
		}()
		timer := time.NewTimer(threshold)
		select {
		case out := <-done:
			timer.Stop()
			result, err = out.result, out.err
		case <-timer.C:
			manager := s.backgroundTools()
			if !manager.tryAdmit() {
				// 上限是硬约束：槽位满时宁可继续同步等，也不无界起后台任务。
				log.Printf("[ai] tool_background capacity=full name=%s, waiting synchronously", t.Function.Name)
				out := <-done
				result, err = out.result, out.err
				break
			}
			handedOff = true
			status = "background"
			task := manager.register(s.backgroundTaskSpec(ctx, t.Function.Name, args, step))
			handle := formatBackgroundHandle(task, threshold)
			if step != nil && s.session != nil {
				if updateErr := s.session.UpdateStep(step.ID, "background", handle); updateErr != nil {
					log.Printf("[ai] tool_background_step_failed id=%s err=%v", task.id, updateErr)
				}
			}
			// defer 不能再覆盖刚写下的 background 状态。
			step = nil
			go func() {
				out := <-done
				manager.complete(s, task, out, cancel)
			}()
			return handle
		case <-ctx.Done():
			timer.Stop()
			cancel()
			return "请求已取消: " + ctx.Err().Error()
		}
	} else {
		result, err = t.Callback(toolCtx, args)
	}
	toolErr = err
	if err != nil {
		if result != "" {
			return toolFailurePrefix + err.Error() + "\n已返回的部分结果:\n" + result
		}
		return toolFailurePrefix + err.Error()
	}
	if toolCtx.Err() != nil {
		toolErr = toolCtx.Err()
		return "工具执行中断，结果可能已产生，请勿自动重试: " + toolCtx.Err().Error()
	}
	status = "succeeded"
	return result
}
