package ai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gobot/adapter"
	"gobot/core"
	"gobot/store/perm"
)

func TestChatHistoryFiltersLocalRecordsAndPagesByTime(t *testing.T) {
	s, q := qqFixture(t)
	q.history = map[string][]core.MessageInfo{"u:3": {
		{MessageID: "m2", UserID: "3", Role: "user", Time: 50, RawMessage: "附件说明", Message: []core.Segment{core.FileSegment("https://example.com/a.zip", "a.zip")}},
		{MessageID: "m3", UserID: "3", Nickname: "成员", Role: "user", Time: 100, RawMessage: "找回keyword的内容"},
		{MessageID: "m4", UserID: "4", Role: "assistant", Nickname: "机器人", Time: 200, RawMessage: "other"},
	}}
	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
	result := s.executeTool(ctx, callFor("get_chat_history", `{"keyword":"KEYWORD","sender_id":"3","start_time":90,"end_time":150}`, "history"))
	var out struct {
		ResultID string                   `json:"result_id"`
		Next     string                   `json:"next_before"`
		Matched  int                      `json:"matched"`
		Messages []map[string]interface{} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(result), &out); err != nil {
		t.Fatal(result, err)
	}
	if out.Matched != 1 || out.Next != "50" || len(out.Messages) != 1 || out.Messages[0]["name"] != "成员" || out.Messages[0]["text"] != "找回keyword的内容" {
		t.Fatal(result)
	}
	// 完整结果包含本批全部消息, 可按指针读取。
	page := s.executeTool(ctx, callFor("qq_read_result", qqEncode(map[string]interface{}{"result_id": out.ResultID, "pointer": "/matches/0"}), "read"))
	if !strings.Contains(page, "找回keyword的内容") || !strings.Contains(page, "m3") {
		t.Fatal(page)
	}
	other := core.WithEvent(context.Background(), securityEvent("4", "", ""))
	if result := s.executeTool(other, callFor("qq_read_result", qqEncode(map[string]interface{}{"result_id": out.ResultID}), "other")); !strings.Contains(result, "仅原发起人") {
		t.Fatal(result)
	}
	// 按时间向更早翻页, 每页的 next_before 是该批最早消息的时间。
	var pages []string
	before := ""
	for range 5 {
		args := map[string]interface{}{"count": 1}
		if before != "" {
			args["before"] = before
		}
		result = s.executeTool(ctx, callFor("get_chat_history", qqEncode(args), "page"))
		out = struct {
			ResultID string                   `json:"result_id"`
			Next     string                   `json:"next_before"`
			Matched  int                      `json:"matched"`
			Messages []map[string]interface{} `json:"messages"`
		}{}
		if err := json.Unmarshal([]byte(result), &out); err != nil {
			t.Fatal(result, err)
		}
		if out.Next == "" || out.Next == before {
			break
		}
		if len(out.Messages) != 1 {
			t.Fatal(result)
		}
		pages = append(pages, out.Messages[0]["message_id"].(string))
		before = out.Next
	}
	if strings.Join(pages, ",") != "m4,m3,m2" {
		t.Fatal("pagination skipped or repeated messages", pages)
	}
	if len(s.approvals.pendings) != 0 {
		t.Fatal("history reading must not request approval")
	}
}

// 回归: 之前测试替身自己实现 RecentMessages, 掩盖了生产适配器没有提升该方法
// 的断链。这里用真实适配器类型 SetSender, 走与 main.go 相同的类型断言。
func TestChatHistoryUsesProductionAdapterCapability(t *testing.T) {
	s, _ := qqFixture(t)
	qq, err := adapter.New(adapter.Config{AppID: "test-app", Secret: "test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	s.bot.SetSender(qq)
	if _, ok := s.bot.Sender.(core.MessageHistory); !ok {
		t.Fatal("真实适配器未实现 core.MessageHistory, get_chat_history 在生产会恒失败")
	}
	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
	result := s.executeTool(ctx, callFor("get_chat_history", `{}`, "real-adapter"))
	if strings.Contains(result, "当前连接不提供聊天记录") {
		t.Fatal(result)
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(result), &out); err != nil || out["result_id"] == "" || out["result_id"] == nil {
		t.Fatalf("真实适配器路径应正常返回结果: %q", result)
	}
}

func TestChatHistoryScopeAndRevocation(t *testing.T) {
	s, q := qqFixture(t)
	q.history = map[string][]core.MessageInfo{
		"g:10": {{MessageID: "a", UserID: "3", Role: "user", Time: 100, RawMessage: "hello"}},
		"g:11": {{MessageID: "b", UserID: "4", Role: "user", Time: 100, RawMessage: "hello"}},
		"u:4":  {{MessageID: "c", UserID: "4", Role: "user", Time: 100, RawMessage: "private"}},
	}
	for _, gid := range []string{"10", "11"} {
		if err := s.perm.SetGroupBot(gid, true); err != nil {
			t.Fatal(err)
		}
		on := true
		if err := s.perm.ConfigureGroupAI(gid, "1", "1", perm.GroupAIPatch{Enabled: &on}); err != nil {
			t.Fatal(err)
		}
	}
	member := core.WithEvent(context.Background(), securityEvent("3", "10", ""))
	result := s.executeTool(member, callFor("get_chat_history", `{}`, "current"))
	var out map[string]interface{}
	if json.Unmarshal([]byte(result), &out) != nil || out["result_id"] == "" {
		t.Fatal(result)
	}
	for _, args := range []string{`{"group_id": "11"}`, `{"user_id": "4"}`, `{"group_id": "10","user_id": "3"}`, `{"before":"invalid"}`, `{"count":0}`, `{"start_time":200,"end_time":100}`} {
		if result := s.executeTool(member, callFor("get_chat_history", args, "invalid")); strings.Contains(result, "result_id") {
			t.Fatal(result)
		}
	}
	for _, uid := range []string{"1", "2"} {
		ctx := core.WithEvent(context.Background(), securityEvent(uid, "", ""))
		if result := s.executeTool(ctx, callFor("get_chat_history", `{"group_id": "11"}`, "cross-group")); !strings.Contains(result, "result_id") {
			t.Fatal(result)
		}
	}
	admin := core.WithEvent(context.Background(), securityEvent("2", "", ""))
	if result := s.executeTool(admin, callFor("get_chat_history", `{"user_id": "4"}`, "private")); !strings.Contains(result, "仅主人") {
		t.Fatal(result)
	}
	ownerGroup := core.WithEvent(context.Background(), securityEvent("1", "10", ""))
	if result := s.executeTool(ownerGroup, callFor("get_chat_history", `{"user_id": "4"}`, "owner-group")); !strings.Contains(result, "仅主人") {
		t.Fatal(result)
	}
	owner := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	if result := s.executeTool(owner, callFor("get_chat_history", `{"user_id": "4"}`, "owner-private")); !strings.Contains(result, "result_id") || !strings.Contains(result, "private") {
		t.Fatal(result)
	}
	off := false
	if err := s.perm.ConfigureGroupAI("10", "1", "1", perm.GroupAIPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if result := s.executeTool(member, callFor("qq_read_result", qqEncode(map[string]interface{}{"result_id": out["result_id"]}), "revoked")); !strings.Contains(result, "已关闭") {
		t.Fatal(result)
	}
}

func TestBrowserInteractionRiskFloor(t *testing.T) {
	tool := Tool{Function: ToolFunction{Name: "browser"}, Risk: RiskLow}
	for _, action := range []string{"open", "screenshot"} {
		if risk, _ := riskForToolCall(tool, map[string]interface{}{"action": action}); risk != RiskLow {
			t.Fatal(risk)
		}
	}
	for _, args := range []map[string]interface{}{{"action": "exec"}, {"action": "open", "steps": []interface{}{map[string]interface{}{"action": "click"}}}} {
		if risk, key := riskForToolCall(tool, args); risk < RiskMedium || key != "browser/interact" {
			t.Fatal(risk, key)
		}
	}
}
