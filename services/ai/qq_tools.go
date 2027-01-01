package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gobot/core"
)

func qqEncode(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

func qqPageInt(args map[string]interface{}, key string, fallback, maximum int) int {
	v, exists := args[key]
	if !exists {
		return fallback
	}
	n := int64From(v)
	if n < 0 {
		return 0
	}
	if n > int64(maximum) {
		return maximum
	}
	return int(n)
}

// Leave room for the JSON envelope and escaping under the agent's result cap.
func (s *Service) qqResultBudget() int {
	capacity := s.cfg.AI.ToolResultMax
	if capacity <= 0 || capacity > 3000 {
		capacity = 3000
	}
	return capacity
}

func (s *Service) qqPageSize() int {
	n := (s.qqResultBudget() - 650) / 2
	if n < 1 {
		n = 1
	}
	return n
}

func (s *Service) qqTextPage(text string, args map[string]interface{}) map[string]interface{} {
	runes := []rune(text)
	start := qqPageInt(args, "offset", 0, len(runes))
	limit := qqPageInt(args, "limit", s.qqPageSize(), s.qqPageSize())
	if limit < 1 {
		limit = s.qqPageSize()
	}
	end := start + limit
	if end > len(runes) {
		end = len(runes)
	}
	page := map[string]interface{}{"json_fragment": string(runes[start:end]), "offset": start, "total_chars": len(runes)}
	if end < len(runes) {
		page["next_offset"] = end
	}
	return page
}

func (s *Service) registerQQTools() {
	list := NewTool("qq_list_actions", "搜索 QQ 官方平台开放给机器人的接口(消息、群管理、成员、入群申请、文件等)。query 可用中文或接口名, 空值列出全部; offset/limit 分页。先查询接口, 再用 qq_describe_action 查看参数并调用。",
		map[string]*ToolParam{"query": {Type: "string"}, "offset": {Type: "integer"}, "limit": {Type: "integer"}}, nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			query, _ := args["query"].(string)
			found := searchQQActions(query)
			start := qqPageInt(args, "offset", 0, len(found))
			limit := qqPageInt(args, "limit", 8, 12)
			if limit < 1 {
				limit = 1
			}
			var rows []interface{}
			end := start
			for end < len(found) && end-start < limit {
				a := found[end]
				row := map[string]interface{}{"action": a.Name, "summary": truncateRunes(a.Summary, 60), "risk": riskForQQAction(a.Name).String()}
				if len([]rune(qqEncode(rows)))+len([]rune(qqEncode(row))) > s.qqResultBudget()-650 && len(rows) > 0 {
					break
				}
				rows = append(rows, row)
				end++
			}
			out := map[string]interface{}{"actions": rows, "total": len(found), "offset": start}
			if end < len(found) {
				out["next_offset"] = end
			}
			return qqEncode(out), nil
		})
	list.Risk = RiskLow
	describe := NewTool("qq_describe_action", "查看 QQ 接口的调用方式: 请求方法、路径和参数(名称、类型、是否必填、含义)。标记为路径参数的填入路径, 其余参数放入 qq_call_api 的 params。offset/limit 分页返回参数列表。",
		map[string]*ToolParam{"action": {Type: "string"}, "offset": {Type: "integer"}, "limit": {Type: "integer"}}, []string{"action"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			action, err := canonicalQQAction(strArg(args, "action"))
			if err != nil {
				return "", err
			}
			a, ok := core.QQActionByName(action)
			if !ok {
				return "", fmt.Errorf("平台未向机器人开放此接口")
			}
			params := a.Params
			start := qqPageInt(args, "offset", 0, len(params))
			end := start + qqPageInt(args, "limit", 6, 8)
			if end > len(params) {
				end = len(params)
			}
			rows := []interface{}{}
			for _, p := range params[start:end] {
				rows = append(rows, map[string]interface{}{
					"name": p.Name, "type": p.Type, "required": p.Required, "description": truncateRunes(p.Description, 90),
				})
			}
			out := map[string]interface{}{
				"action": action, "summary": truncateRunes(a.Summary, 90), "method": a.Method, "path": a.Path,
				"risk": riskForQQAction(action).String(), "fields": rows, "total_fields": len(params),
			}
			if end < len(params) {
				out["next_offset"] = end
			}
			return qqEncode(out), nil
		})
	describe.Risk = RiskLow
	call := NewTool("qq_call_api", "调用 QQ 官方平台接口。仅主人/配置管理员; 参数放入 params 原生 JSON 对象, 不要转字符串。先 qq_describe_action。真实主人发起时免审核, 其他用户按具体接口审批; 上传类接口仅限主人。标识类参数(group_id、user_id 等)传字符串。结果带 result_id, 可用 qq_read_result 分页读取。错误或结果不确定时不要自动重试。",
		map[string]*ToolParam{"action": {Type: "string"}, "params": {Type: "object"}}, []string{"action", "params"}, s.callQQAPI)
	call.Risk = RiskLow // The execution boundary computes a hard floor per action.
	call.Authorize = s.authorizeQQCall
	call.Timeout = 2 * time.Minute
	read := NewTool("qq_read_result", "读取已执行 QQ 接口或聊天历史的完整结果, 绝不重复执行操作。仅原发起人、原会话。result_id 来自 qq_call_api 或 get_chat_history; pointer 选 RFC6901 路径(如 /messages/0、/matches/0), offset/limit 按字符分页返回 json_fragment。",
		map[string]*ToolParam{"result_id": {Type: "string"}, "pointer": {Type: "string"}, "offset": {Type: "integer"}, "limit": {Type: "integer"}}, []string{"result_id"}, s.readQQResult)
	read.Risk = RiskLow
	s.tools = append(s.tools, list, describe, call, read)
}

type qqStoredResult struct {
	UserID  string          `json:"user_id"`
	GroupID string          `json:"group_id"`
	Private bool            `json:"private"`
	Action  string          `json:"action"`
	Created time.Time       `json:"created"`
	Data    json.RawMessage `json:"data"`
	History *qqHistoryScope `json:"history,omitempty"`
}

func (s *Service) qqResultDir() string {
	root := s.cfg.Data.Dir
	if root == "" {
		root = "data"
	}
	return filepath.Join(root, "qq-results")
}

// Bound runtime storage even when queries return large results.
// Only our random result names are eligible; never traverse links/directories.
func (s *Service) cleanQQResults(now time.Time) {
	s.qqResultMu.Lock()
	defer s.qqResultMu.Unlock()
	if !s.qqCleanupAt.IsZero() && now.Sub(s.qqCleanupAt) < time.Hour {
		return
	}
	entries, err := os.ReadDir(s.qqResultDir())
	if err != nil {
		return
	}
	s.qqCleanupAt = now
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		if !qqResultIDPattern.MatchString(strings.TrimSuffix(entry.Name(), ".json")) {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(s.qqResultDir(), entry.Name()))
		}
	}
}

// maxQQResultBytes 单次接口结果允许保存的最大体积。
const maxQQResultBytes = 32 << 20

func (s *Service) callQQAPI(ctx context.Context, args map[string]interface{}) (string, error) {
	// Keep authorization here too: callers must not bypass it via the callback.
	if err := s.authorizeQQCall(ctx, args); err != nil {
		return "", err
	}
	action, params, err := qqCallArgs(args)
	if err != nil {
		return "", err
	}
	client, ok := s.bot.Sender.(core.QQAPIClient)
	if !ok {
		return "", fmt.Errorf("当前连接不支持原生 QQ 接口")
	}
	data, err := client.CallQQAPI(ctx, action, params)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("QQ 调用已结束但请求取消, 结果不确定: %w", err)
	}
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	if !json.Valid(data) {
		return "", fmt.Errorf("QQ 返回无效 JSON, 结果不确定")
	}
	if len(data) > maxQQResultBytes {
		return "", fmt.Errorf("QQ 结果超过大小上限, 未能保存; 操作可能已完成, 不要自动重试")
	}
	ev := core.EventFrom(ctx)
	resultID, err := s.saveQQResult(qqStoredResult{UserID: ev.UserID, GroupID: ev.GroupID, Private: ev.IsPrivate(), Action: action, Created: time.Now(), Data: data})
	if err != nil {
		return "", fmt.Errorf("QQ 操作已返回成功, 但保存结果失败, 不要重复执行: %w", err)
	}
	out := s.qqTextPage(string(data), nil)
	out["success"] = true
	out["action"] = action
	out["result_id"] = resultID
	return qqEncode(out), nil
}

var qqResultIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Service) readQQResult(ctx context.Context, args map[string]interface{}) (string, error) {
	id, _ := args["result_id"].(string)
	if !qqResultIDPattern.MatchString(id) {
		return "", fmt.Errorf("无效的 result_id")
	}
	data, err := os.ReadFile(filepath.Join(s.qqResultDir(), id+".json"))
	if err != nil {
		return "", err
	}
	var record qqStoredResult
	if err := decodeQQJSON(data, &record); err != nil {
		return "", err
	}
	ev := core.EventFrom(ctx)
	if ev == nil || ev.UserID != record.UserID || ev.GroupID != record.GroupID || ev.IsPrivate() != record.Private {
		return "", errNoPermission("QQ 结果仅原发起人在原会话读取")
	}
	if record.History != nil {
		if err := s.authorizeHistory(ctx, *record.History); err != nil {
			return "", err
		}
	} else {
		if s.bot.Cfg.Bot.MasterID != ev.UserID && !isAdmin(s.bot, ev.UserID) {
			return "", errNoPermission("QQ 接口权限已撤销")
		}
		if err := s.authorizeQQCall(ctx, map[string]interface{}{"action": record.Action, "params": map[string]interface{}{}}); err != nil {
			return "", err
		}
	}
	if time.Since(record.Created) > 24*time.Hour {
		return "", fmt.Errorf("QQ 结果已超过 24 小时读取期限")
	}
	if pointer, _ := args["pointer"].(string); pointer != "" {
		var v interface{}
		if err := decodeQQJSON(record.Data, &v); err != nil {
			return "", err
		}
		selected, err := qqJSONPointer(v, pointer)
		if err != nil {
			return "", err
		}
		record.Data = json.RawMessage(qqEncode(selected))
	}
	out := s.qqTextPage(string(record.Data), args)
	out["result_id"] = id
	out["action"] = record.Action
	return qqEncode(out), nil
}
