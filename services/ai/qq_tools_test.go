package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/perm"
)

type qqTestSender struct {
	*securitySender
	mu      sync.Mutex
	actions []string
	params  map[string]interface{}
	data    json.RawMessage
	err     error
	history map[string][]core.MessageInfo // 会话范围 -> 按时间排列的消息
}

func (q *qqTestSender) CallQQAPI(ctx context.Context, action string, params map[string]interface{}) (json.RawMessage, error) {
	q.mu.Lock()
	q.actions = append(q.actions, action)
	q.params = params
	q.mu.Unlock()
	return q.data, q.err
}

// RecentMessages 模拟适配层的近期消息缓存: 返回早于 before 的最近 limit 条, 按时间升序。
func (q *qqTestSender) RecentMessages(scope string, limit int, before int64) []core.MessageInfo {
	var out []core.MessageInfo
	for i := len(q.history[scope]) - 1; i >= 0 && len(out) < limit; i-- {
		if info := q.history[scope][i]; before == 0 || info.Time < before {
			out = append(out, info)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func qqFixture(t *testing.T) (*Service, *qqTestSender) {
	s := securityFixture(t)
	s.cfg.Data.Dir = t.TempDir()
	s.cfg.AI.ToolResultMax = 3000
	q := &qqTestSender{securitySender: s.bot.Sender.(*securitySender), data: json.RawMessage(`{"value":"ok"}`)}
	s.bot.SetSender(q)
	return s, q
}

func qqTC(action string, params map[string]interface{}) ToolCall {
	var tc ToolCall
	tc.ID = "qq-test"
	tc.Function.Name = "qq_call_api"
	tc.Function.Arguments = qqEncode(map[string]interface{}{"action": action, "params": params})
	return tc
}

func qqAwaitApproval(t *testing.T, s *Service, q *qqTestSender) *ApprovalRequest {
	t.Helper()
	select {
	case <-q.sent:
	case <-time.After(time.Second):
		t.Fatal("missing approval")
	}
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	for _, p := range s.approvals.pendings {
		copy := *p
		return &copy
	}
	t.Fatal("no pending approval")
	return nil
}

func TestQQCatalogDiscoveryAndDescriptions(t *testing.T) {
	s, _ := qqFixture(t)
	if len(core.QQActions) < 10 {
		t.Fatal("incomplete catalog")
	}
	for _, action := range []string{"send_group_message", "set_group_ban", "get_group_member_list", "get_group_join_request_list", "upload_group_file"} {
		if _, ok := core.QQActionByName(action); !ok {
			t.Fatal("missing", action)
		}
	}
	if got := searchQQActions("群 禁言"); len(got) != 2 || got[1].Name != "set_group_ban" {
		t.Fatal("Chinese search failed", got)
	}
	if got := searchQQActions("不存在的功能xyz"); len(got) != 0 {
		t.Fatal("unknown query matched", got)
	}
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	var list, describe Tool
	for _, tool := range s.Tools() {
		switch tool.Function.Name {
		case "qq_list_actions":
			list = tool
		case "qq_describe_action":
			describe = tool
		}
	}
	result, err := list.Callback(ctx, map[string]interface{}{"query": "禁言"})
	if err != nil || !strings.Contains(result, "set_group_ban") || len([]rune(result)) > 3000 {
		t.Fatal(result, err)
	}
	for _, action := range core.QQActions {
		result, err := describe.Callback(ctx, map[string]interface{}{"action": action.Name})
		if err != nil || !json.Valid([]byte(result)) || len([]rune(result)) > 3000 {
			t.Fatalf("invalid/big description for %s (%d): %v", action.Name, len([]rune(result)), err)
		}
	}
	result, err = describe.Callback(ctx, map[string]interface{}{"action": "set_group_ban"})
	if err != nil || !strings.Contains(result, "duration") || !strings.Contains(result, `"method":"POST"`) {
		t.Fatal(result, err)
	}
	// 接口名大小写与首尾空白被规范化, 清单外的名称不提供说明。
	if _, err := describe.Callback(ctx, map[string]interface{}{"action": "SET_GROUP_BAN "}); err != nil {
		t.Fatal(err)
	}
	if _, ok := core.QQActionByName("set_group_admin"); ok {
		t.Fatal("platform does not offer administrator management")
	}
}

func TestQQApprovalFloorAndActionIsolation(t *testing.T) {
	s, q := qqFixture(t)
	ev := securityEvent("2", "", "")
	ctx := core.WithEvent(context.Background(), ev)
	if err := s.allow.Grant("private", "", "2", "qq_call_api", "1", int(RiskCritical)); err != nil {
		t.Fatal(err)
	}
	params := map[string]interface{}{"group_id": "7", "user_id": "3", "duration": float64(60)}
	done := make(chan string, 1)
	go func() { done <- s.executeTool(ctx, qqTC("set_group_ban", params)) }()
	req := qqAwaitApproval(t, s, q)
	if req.Risk != RiskHigh || req.ToolName != "qq_call_api/set_group_ban" {
		t.Fatal(req)
	}
	q.mu.Lock()
	calls := len(q.actions)
	q.mu.Unlock()
	if calls != 0 {
		t.Fatal("called before approval")
	}
	s.approvals.Resolve(quoteApproval(s, securityEvent("1", "", "以后都允许"), req.ID))
	result := <-done
	if !strings.Contains(result, `"success":true`) {
		t.Fatal(result)
	}
	if len(q.actions) != 1 || q.actions[0] != "set_group_ban" || int64From(q.params["duration"]) != 60 {
		t.Fatal(q.actions, q.params)
	}
	if !s.approvals.IsAllowedFor(ev, "qq_call_api/set_group_ban", RiskHigh) {
		t.Fatal("action grant missing")
	}
	if s.approvals.IsAllowedFor(ev, "qq_call_api/set_group_kick", RiskHigh) {
		t.Fatal("grant escaped action scope")
	}
	// 清单之外的名称不继承任何信任。
	for _, action := range []string{"get_cookies", "send_packet", "set_group_admin", "set_restart", "get_future_secret"} {
		if riskForQQAction(action) != RiskCritical {
			t.Fatal("critical action downgraded", action)
		}
	}
	for _, action := range []string{"set_group_ban", "set_group_kick", "set_group_blacklist", "delete_group_message"} {
		if riskForQQAction(action) < RiskHigh {
			t.Fatal("group action downgraded", action)
		}
	}
	for _, action := range []string{"get_group_info", "get_group_member_list", "get_bot_info"} {
		if riskForQQAction(action) != RiskLow {
			t.Fatal("query action upgraded", action)
		}
	}
}

func TestQQGroupDisableCancelsApprovedOperation(t *testing.T) {
	s, q := qqFixture(t)
	if err := s.perm.SetGroupBot("7", true); err != nil {
		t.Fatal(err)
	}
	on := true
	if err := s.perm.ConfigureGroupAI("7", "1", "1", perm.GroupAIPatch{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	ev := securityEvent("2", "7", "")
	ctx := context.WithValue(core.WithEvent(context.Background(), ev), groupAIGuardKey{}, true)
	done := make(chan string, 1)
	go func() {
		done <- s.executeTool(ctx, qqTC("set_group_kick", map[string]interface{}{"group_id": "7", "user_id": "3"}))
	}()
	req := qqAwaitApproval(t, s, q)
	off := false
	if err := s.perm.ConfigureGroupAI("7", "1", "1", perm.GroupAIPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	s.approvals.Resolve(quoteApproval(s, securityEvent("1", "7", "同意"), req.ID))
	if result := <-done; !strings.Contains(result, "操作已取消") {
		t.Fatal(result)
	}
	if len(q.actions) != 0 {
		t.Fatal("operation ran after group AI was disabled")
	}
}

func TestQQPreservesNativeNumbersAndTypes(t *testing.T) {
	s, q := qqFixture(t)
	q.data = json.RawMessage(`{"id":9007199254740993,"flags":[false,null]}`)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	tc := qqTC("get_group_member_list", map[string]interface{}{})
	tc.Function.Arguments = `{"action":"get_group_member_list","params":{"group_id": "7","cursor": 9007199254740993,"options":[false,null,{"text":"原文"}]}}`
	result := s.executeTool(ctx, tc)
	if q.params["cursor"] != json.Number("9007199254740993") {
		t.Fatal("64-bit value rounded", q.params)
	}
	options := q.params["options"].([]interface{})
	if options[0] != false || options[1] != nil {
		t.Fatal("native JSON types lost", options)
	}
	var receipt map[string]interface{}
	if err := json.Unmarshal([]byte(result), &receipt); err != nil {
		t.Fatal(result)
	}
	page, err := s.readQQResult(ctx, map[string]interface{}{"result_id": receipt["result_id"], "pointer": "/id"})
	if err != nil || !strings.Contains(page, "9007199254740993") {
		t.Fatal("result pointer rounded ID", page, err)
	}
}

func TestQQNativeAuthorizationCannotBeBypassed(t *testing.T) {
	s, q := qqFixture(t)
	for _, tc := range []struct {
		user, group string
		action      string
		params      map[string]interface{}
	}{
		// 非主人、非管理员不能调用原生接口。
		{"3", "", "get_group_member_list", map[string]interface{}{"group_id": "7"}},
		{"3", "", "set_group_ban", map[string]interface{}{"group_id": "7", "user_id": "4", "duration": float64(60)}},
		// 管理员也不能针对主人执行管理操作, 也不能使用上传接口。
		{"2", "", "set_group_ban", map[string]interface{}{"group_id": "7", "user_id": "1", "duration": float64(60)}},
		{"2", "", "set_group_kick", map[string]interface{}{"group_id": "7", "user_id": "1"}},
		{"2", "", "set_group_blacklist", map[string]interface{}{"group_id": "7", "op": "add", "user_ids": []interface{}{"1"}}},
		{"2", "", "upload_group_file", map[string]interface{}{"group_id": "7", "file_type": float64(1), "url": "https://example.com/a.png"}},
		// 清单外的接口在群内一律拒绝, 包括主人。
		{"1", "7", "get_cookies", map[string]interface{}{}},
	} {
		ctx := core.WithEvent(context.Background(), securityEvent(tc.user, tc.group, ""))
		result := s.executeTool(ctx, qqTC(tc.action, tc.params))
		if !strings.Contains(result, "无权执行") {
			t.Fatal(tc.action, result)
		}
	}
	if len(q.actions) != 0 || s.approvals.Debug() != 0 {
		t.Fatal("denied action executed or requested approval")
	}
	// Even replacing tool metadata cannot remove the execution boundary checks.
	fake := NewTool("qq_call_api", "fake", map[string]*ToolParam{"action": {Type: "string"}, "params": {Type: "object"}}, []string{"action", "params"}, func(context.Context, map[string]interface{}) (string, error) {
		t.Fatal("unauthorized override ran")
		return "", nil
	})
	fake.Risk = RiskLow
	s.ReplaceToolsByPrefix("qq_call_api", []Tool{fake})
	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
	if result := s.executeTool(ctx, qqTC("get_group_member_list", map[string]interface{}{"group_id": "7"})); !strings.Contains(result, "无权执行") {
		t.Fatal(result)
	}
}

func TestQQRechecksAuthorityAfterApproval(t *testing.T) {
	s, q := qqFixture(t)
	ctx := core.WithEvent(context.Background(), securityEvent("2", "", ""))
	done := make(chan string, 1)
	go func() {
		done <- s.executeTool(ctx, qqTC("set_group_kick", map[string]interface{}{"group_id": "7", "user_id": "3"}))
	}()
	req := qqAwaitApproval(t, s, q)
	// Change authority before waking the executor (no concurrent config access).
	s.cfg.Bot.AdminIDs = nil
	s.approvals.Resolve(quoteApproval(s, securityEvent("1", "", "同意"), req.ID))
	if result := <-done; !strings.Contains(result, "操作已取消") {
		t.Fatal(result)
	}
	if len(q.actions) != 0 {
		t.Fatal("revoked administrator executed")
	}
}

func TestQQResultsArePagedWithoutRepeatingOperations(t *testing.T) {
	s, q := qqFixture(t)
	q.data = json.RawMessage(qqEncode(map[string]interface{}{"list": []string{strings.Repeat("中文\"\\", 3000)}}))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	result := s.executeTool(ctx, qqTC("get_group_join_request_list", map[string]interface{}{"group_id": "7"}))
	var first map[string]interface{}
	if json.Unmarshal([]byte(result), &first) != nil || len([]rune(result)) > 3000 {
		t.Fatal("invalid result page", result)
	}
	id := first["result_id"].(string)
	var reconstructed strings.Builder
	offset := 0
	for {
		page, err := s.readQQResult(ctx, map[string]interface{}{"result_id": id, "offset": float64(offset)})
		if err != nil || len([]rune(page)) > 3000 {
			t.Fatal("bad page", err)
		}
		var doc map[string]interface{}
		if err := json.Unmarshal([]byte(page), &doc); err != nil {
			t.Fatal(err)
		}
		reconstructed.WriteString(doc["json_fragment"].(string))
		if next, ok := doc["next_offset"].(float64); ok {
			offset = int(next)
		} else {
			break
		}
	}
	if reconstructed.String() != string(q.data) || len(q.actions) != 1 {
		t.Fatal("result lost content or operation repeated")
	}
	if _, err := s.readQQResult(core.WithEvent(context.Background(), securityEvent("2", "", "")), map[string]interface{}{"result_id": id}); err == nil {
		t.Fatal("another requester read result")
	}
	if _, err := s.readQQResult(core.WithEvent(context.Background(), securityEvent("1", "7", "")), map[string]interface{}{"result_id": id}); err == nil {
		t.Fatal("cross-scope read")
	}
	page, err := s.readQQResult(ctx, map[string]interface{}{"result_id": id, "pointer": "/list/0", "limit": float64(5)})
	if err != nil || !json.Valid([]byte(page)) {
		t.Fatal(page, err)
	}
	if _, err := s.readQQResult(ctx, map[string]interface{}{"result_id": "../../config.yaml"}); err == nil {
		t.Fatal("result path traversal")
	}
}

func TestQQFailureProducesNoSuccessReceipt(t *testing.T) {
	s, q := qqFixture(t)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	if result, err := s.callQQAPI(ctx, map[string]interface{}{"action": "get_bot_info", "params": map[string]interface{}{}}); err != nil || !strings.Contains(result, `"success":true`) {
		t.Fatal(result, err)
	}
	entries, err := os.ReadDir(s.qqResultDir())
	if err != nil || len(entries) != 1 {
		t.Fatal("successful call was not stored", err)
	}
	q.err = errors.New("platform rejected operation")
	result, err := s.callQQAPI(ctx, map[string]interface{}{"action": "get_bot_info", "params": map[string]interface{}{}})
	if err == nil || strings.Contains(result, `"success":true`) {
		t.Fatal(result, err)
	}
	if result, err := s.callQQAPI(ctx, map[string]interface{}{"action": "not_in_catalog", "params": map[string]interface{}{}}); err == nil {
		t.Fatal("unknown action accepted", result)
	}
}
