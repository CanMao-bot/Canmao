package dshbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gobot/services/ai"
)

// Tools returns the AI tools exposed by the bridge. Every tool is gated on the
// real Canmao requester being master or admin (authority >= LevelSuper).
func (s *Service) Tools() []ai.Tool {
	tools := []ai.Tool{
		s.toolListSessions(),
		s.toolGetSession(),
		s.toolListModels(),
		s.toolControlSession(),
		s.toolCreateSession(),
		s.toolPromptSession(),
		s.toolCancelSession(),
		s.toolWaitSession(),
		s.toolBridgeStatus(),
	}
	for i := range tools {
		tools[i].Authorize = s.authorizeTool
	}
	return tools
}

func (s *Service) toolListSessions() ai.Tool {
	return ai.NewTool("dsh_list_sessions",
		"列出 DSH（DeepSeek Harness）的任务会话：模型、思考强度、团队协作、权限范围、运行状态与是否会在完成后唤醒 Canmao。默认不列出 subagent 子会话，最多返回 30 条（可用 limit 调整）。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"include_subagents": {Type: "boolean", Description: "是否包含 subagent 子会话，默认 false"},
			"running_only":      {Type: "boolean", Description: "只返回正在运行的会话，默认 false"},
			"limit":             {Type: "integer", Description: "最多返回多少条，默认 30，最大 200"},
		}, nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			includeSubagents, _ := optBool(args, "include_subagents")
			runningOnly, _ := optBool(args, "running_only")
			limit, _ := optInt(args, "limit")
			if limit <= 0 {
				limit = 30
			}
			if limit > 200 {
				limit = 200
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			list, err := s.client.ListSessions(reqCtx, caller)
			if err != nil {
				return "查询 DSH 会话失败: " + err.Error(), nil
			}
			items := make([]map[string]interface{}, 0, len(list.Items))
			for _, item := range list.Items {
				if !includeSubagents && item.Origin == "subagent" {
					continue
				}
				if runningOnly && !item.Running {
					continue
				}
				entry := map[string]interface{}{
					"session_id": item.SessionID,
					"title":      item.Title,
					"cwd":        item.Cwd,
					"running":    item.Running,
					"active":     item.Active,
					"watched":    item.Watched,
					"updated_at": item.UpdatedAt,
				}
				if item.Origin != "" {
					entry["origin"] = item.Origin
				}
				if item.Model != nil {
					entry["provider"] = item.Model.Provider
					entry["model"] = item.Model.Model
					entry["reasoning_effort"] = item.Model.ReasoningEffort
				}
				if item.TeamEnabled != nil {
					entry["team_enabled"] = *item.TeamEnabled
				}
				if item.PermissionPreset != "" {
					entry["permission_preset"] = item.PermissionPreset
				}
				items = append(items, entry)
				if len(items) >= limit {
					break
				}
			}
			return marshalToolResult(map[string]interface{}{
				"total": list.Count,
				"count": len(items),
				"items": items,
			}), nil
		})
}

func (s *Service) toolGetSession() ai.Tool {
	return ai.NewTool("dsh_get_session",
		"查看一个 DSH 会话的详情：当前模型与思考强度、团队协作、权限预设、运行状态、最近输出与队列状态。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"session_id": {Type: "string", Description: "DSH 会话 ID"},
		}, []string{"session_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			sessionID := strings.TrimSpace(strArg(args, "session_id"))
			if sessionID == "" {
				return "缺少 session_id", nil
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			info, err := s.client.GetSession(reqCtx, caller, sessionID)
			if err != nil {
				return "查询 DSH 会话失败: " + err.Error(), nil
			}
			return marshalToolResult(info), nil
		})
}

func (s *Service) toolListModels() ai.Tool {
	return ai.NewTool("dsh_list_models",
		"列出 DSH 当前可用的模型与各模型支持的思考强度档位。仅主人或管理员可用。",
		map[string]*ai.ToolParam{}, nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			catalog, err := s.client.Models(reqCtx, caller)
			if err != nil {
				return "查询 DSH 模型列表失败: " + err.Error(), nil
			}
			var defaultSel interface{}
			if len(catalog.Default) > 0 {
				_ = json.Unmarshal(catalog.Default, &defaultSel)
			}
			providers := make([]map[string]interface{}, 0, len(catalog.Groups))
			for _, group := range catalog.Groups {
				models := make([]map[string]interface{}, 0, len(group.Models))
				for _, model := range group.Models {
					entry := map[string]interface{}{"id": model.ID, "name": model.Name}
					if model.Reasoning != nil {
						efforts := make([]string, 0, len(model.Reasoning.Efforts))
						for _, effort := range model.Reasoning.Efforts {
							efforts = append(efforts, effort.ID)
						}
						entry["efforts"] = efforts
						if model.Reasoning.DefaultEffort != "" {
							entry["default_effort"] = model.Reasoning.DefaultEffort
						}
					}
					models = append(models, entry)
				}
				providers = append(providers, map[string]interface{}{
					"id":     group.ID,
					"name":   group.Name,
					"models": models,
				})
			}
			return marshalToolResult(map[string]interface{}{
				"default":   defaultSel,
				"providers": providers,
			}), nil
		})
}

func (s *Service) toolControlSession() ai.Tool {
	return ai.NewTool("dsh_control_session",
		"控制指定 DSH 会话：切换模型与思考强度（设置模型时思考强度默认 max，除非显式指定）、开关团队协作（Agent Teams）、切换权限预设（沙箱+审批策略）或审批策略、修改标题。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"session_id":        {Type: "string", Description: "DSH 会话 ID"},
			"provider":          {Type: "string", Description: "模型提供方 ID（可选）"},
			"model":             {Type: "string", Description: "模型 ID（可选）"},
			"reasoning_effort":  {Type: "string", Description: "思考强度，如 off/low/medium/high/max；设置模型时缺省为 max；传空串表示不指定思考强度"},
			"team_enabled":      {Type: "boolean", Description: "是否启用团队协作（Agent Teams）"},
			"permission_preset": {Type: "string", Description: "权限预设名，如 workspace-write / danger-full-access（具体可用值以 DSH 为准）"},
			"approval_policy":   {Type: "string", Description: "审批策略", Enum: []string{"ask", "never"}},
			"title":             {Type: "string", Description: "会话标题"},
			"watch":             {Type: "boolean", Description: "是否在该会话轮次结束后唤醒 Canmao，默认 true"},
		}, []string{"session_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			sessionID := strings.TrimSpace(strArg(args, "session_id"))
			if sessionID == "" {
				return "缺少 session_id", nil
			}
			request := ControlRequest{}
			if v, ok := optString(args, "provider"); ok {
				request.Provider = v
			}
			if v, ok := optString(args, "model"); ok {
				request.Model = v
			}
			if _, present := args["reasoning_effort"]; present {
				v := strings.TrimSpace(strArg(args, "reasoning_effort"))
				request.ReasoningEffort = &v
			}
			if v, ok := optBool(args, "team_enabled"); ok {
				request.TeamEnabled = &v
			}
			if v, ok := optString(args, "permission_preset"); ok {
				request.PermissionPreset = v
			}
			if v, ok := optString(args, "approval_policy"); ok {
				request.ApprovalPolicy = v
			}
			if v, ok := optString(args, "title"); ok {
				request.Title = v
			}
			if v, ok := optBool(args, "watch"); ok {
				request.Watch = &v
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			info, err := s.client.ControlSession(reqCtx, caller, sessionID, request)
			if err != nil {
				return "控制 DSH 会话失败: " + err.Error(), nil
			}
			s.linkSession(ctx, sessionID, info.Title)
			return marshalToolResult(info), nil
		})
}

func (s *Service) toolCreateSession() ai.Tool {
	return ai.NewTool("dsh_create_session",
		"在 DSH 创建一个新任务会话，可选设置工作目录、Agent 预设、模型与思考强度（默认 max）、团队协作、权限预设并立即投递提示词。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"cwd":               {Type: "string", Description: "工作目录（可选）"},
			"workspace_id":      {Type: "string", Description: "DSH 工作区 ID（可选）"},
			"agent_preset":      {Type: "string", Description: "Agent 预设 ID（可选）"},
			"title":             {Type: "string", Description: "会话标题（可选）"},
			"provider":          {Type: "string", Description: "模型提供方 ID（可选）"},
			"model":             {Type: "string", Description: "模型 ID（可选）"},
			"reasoning_effort":  {Type: "string", Description: "思考强度，缺省 max"},
			"team_enabled":      {Type: "boolean", Description: "是否启用团队协作（Agent Teams）"},
			"permission_preset": {Type: "string", Description: "权限预设名（可选）"},
			"prompt":            {Type: "string", Description: "创建后立即发送的提示词（可选）"},
			"mode":              {Type: "string", Description: "提示词投递方式", Enum: []string{"queue", "steer"}},
			"watch":             {Type: "boolean", Description: "是否在该会话轮次结束后唤醒 Canmao，默认 true"},
		}, nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			request := CreateRequest{}
			if v, ok := optString(args, "cwd"); ok {
				request.Cwd = v
			}
			if v, ok := optString(args, "workspace_id"); ok {
				request.WorkspaceID = v
			}
			if v, ok := optString(args, "agent_preset"); ok {
				request.AgentPreset = v
			}
			if v, ok := optString(args, "title"); ok {
				request.Title = v
			}
			if v, ok := optString(args, "provider"); ok {
				request.Provider = v
			}
			if v, ok := optString(args, "model"); ok {
				request.Model = v
			}
			if _, present := args["reasoning_effort"]; present {
				v := strings.TrimSpace(strArg(args, "reasoning_effort"))
				request.ReasoningEffort = &v
			}
			if v, ok := optBool(args, "team_enabled"); ok {
				request.TeamEnabled = &v
			}
			if v, ok := optString(args, "permission_preset"); ok {
				request.PermissionPreset = v
			}
			if v, ok := optString(args, "prompt"); ok {
				request.Prompt = v
			}
			if v, ok := optString(args, "mode"); ok {
				request.Mode = v
			}
			if v, ok := optBool(args, "watch"); ok {
				request.Watch = &v
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			info, err := s.client.CreateSession(reqCtx, caller, request)
			if err != nil {
				return "创建 DSH 会话失败: " + err.Error(), nil
			}
			s.linkSession(ctx, info.SessionID, info.Title)
			return marshalToolResult(info), nil
		})
}

func (s *Service) toolPromptSession() ai.Tool {
	return ai.NewTool("dsh_prompt_session",
		"向指定 DSH 会话发送提示词（queue=排队新开一轮，steer=插入当前轮）。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"session_id": {Type: "string", Description: "DSH 会话 ID"},
			"text":       {Type: "string", Description: "要发送的提示词"},
			"mode":       {Type: "string", Description: "投递方式", Enum: []string{"queue", "steer"}},
		}, []string{"session_id", "text"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			sessionID := strings.TrimSpace(strArg(args, "session_id"))
			text := strArg(args, "text")
			if sessionID == "" || strings.TrimSpace(text) == "" {
				return "缺少 session_id 或 text", nil
			}
			mode := strings.TrimSpace(strArg(args, "mode"))
			if mode != "steer" {
				mode = "queue"
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			result, err := s.client.PromptSession(reqCtx, caller, sessionID, text, mode)
			if err != nil {
				return "向 DSH 会话发送提示词失败: " + err.Error(), nil
			}
			s.linkSession(ctx, sessionID, "")
			return marshalToolResult(result), nil
		})
}

func (s *Service) toolCancelSession() ai.Tool {
	return ai.NewTool("dsh_cancel_session",
		"取消指定 DSH 会话当前正在执行的一轮（保留排队中的待处理输入）。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"session_id": {Type: "string", Description: "DSH 会话 ID"},
		}, []string{"session_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			sessionID := strings.TrimSpace(strArg(args, "session_id"))
			if sessionID == "" {
				return "缺少 session_id", nil
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			result, err := s.client.CancelSession(reqCtx, caller, sessionID)
			if err != nil {
				return "取消 DSH 会话失败: " + err.Error(), nil
			}
			return marshalToolResult(result), nil
		})
}

func (s *Service) toolWaitSession() ai.Tool {
	return ai.NewTool("dsh_wait_session",
		"等待指定 DSH 会话空闲并返回最近一条助手输出。仅主人或管理员可用。",
		map[string]*ai.ToolParam{
			"session_id": {Type: "string", Description: "DSH 会话 ID"},
			"timeout_ms": {Type: "integer", Description: "最长等待毫秒数，默认 30000，最大 300000"},
		}, []string{"session_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			sessionID := strings.TrimSpace(strArg(args, "session_id"))
			if sessionID == "" {
				return "缺少 session_id", nil
			}
			timeoutMs, _ := optInt(args, "timeout_ms")
			waitCtx, cancel := context.WithTimeout(ctx, s.timeout()+time.Duration(timeoutMs)*time.Millisecond+5*time.Second)
			defer cancel()
			result, err := s.client.WaitSession(waitCtx, caller, sessionID, timeoutMs)
			if err != nil {
				return "等待 DSH 会话失败: " + err.Error(), nil
			}
			return marshalToolResult(result), nil
		})
}

func (s *Service) toolBridgeStatus() ai.Tool {
	return ai.NewTool("dsh_bridge_status",
		"检查 DSH 桥接是否连通并列出已关联的 DSH 会话。仅主人或管理员可用。",
		map[string]*ai.ToolParam{}, nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			caller, err := s.callerFromContext(ctx)
			if err != nil {
				return err.Error(), nil
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.timeout())
			defer cancel()
			health, err := s.client.Health(reqCtx, caller)
			out := map[string]interface{}{
				"dsh_url":   s.client.base(),
				"connected": err == nil,
				"links":     s.links.snapshot(),
			}
			if err != nil {
				out["error"] = err.Error()
			} else {
				out["health"] = health
			}
			return marshalToolResult(out), nil
		})
}

func (l *linkStore) snapshot() map[string]linkRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]linkRecord, len(l.sessions))
	for id, rec := range l.sessions {
		out[id] = rec
	}
	return out
}

func marshalToolResult(value interface{}) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("结果序列化失败: %v", err)
	}
	return string(data)
}

// strArg reads a string-ish argument (models sometimes send numbers).
func strArg(args map[string]interface{}, key string) string {
	value, ok := args[key]
	if !ok || value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func optString(args map[string]interface{}, key string) (string, bool) {
	value, ok := args[key]
	if !ok || value == nil {
		return "", false
	}
	text := strings.TrimSpace(strArg(args, key))
	if text == "" {
		return "", false
	}
	return text, true
}

func optBool(args map[string]interface{}, key string) (bool, bool) {
	value, ok := args[key]
	if !ok || value == nil {
		return false, false
	}
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, false
		}
		return parsed, true
	default:
		return false, false
	}
}

func optInt(args map[string]interface{}, key string) (int, bool) {
	value, ok := args[key]
	if !ok || value == nil {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}
