package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/hooks"
	"gobot/store/perm"
	"gobot/store/usage"
)

func enableTestGroupAI(t *testing.T, s *Service, gid string) {
	t.Helper()
	if err := s.perm.SetGroupBot(gid, true); err != nil {
		t.Fatal(err)
	}
	on := true
	if err := s.perm.ConfigureGroupAI(gid, "1", "1", perm.GroupAIPatch{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
}

func drainSent(s *Service) []string {
	var out []string
	for {
		select {
		case text := <-s.bot.Sender.(*securitySender).sent:
			out = append(out, text)
		default:
			return out
		}
	}
}

func TestHookTurnRunsButStaysSilentInUnannouncedGroup(t *testing.T) {
	s := securityFixture(t)
	st := attachTestUsage(t, s)
	enableTestGroupAI(t, s, "G")
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "hook reply") })
	se, err := s.session.GetCurrent("group", "G", "", "")
	if err != nil {
		t.Fatal(err)
	}
	turn := hooks.TurnRequest{ParentSession: se.ID, Scope: "group", GroupID: "G", ActorID: "3", BatchID: "batch-silent"}
	reply, err := s.RunHookTurn(context.Background(), turn)
	if err != nil {
		t.Fatal(err)
	}
	if reply != "hook reply" {
		t.Fatalf("reply=%q", reply)
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("未 @ 的群不得因钩子说话，实际发送: %v", got)
	}
	s.CloseUsage()
	rows, err := st.Query(context.Background(), 0, time.Now().Add(time.Hour).Unix(), usage.ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.Key == core.UsageCategoryAux+"hook" && r.Calls > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("钩子轮次未写入 aux:hook 桶: %+v", rows)
	}
}

func TestHookTurnAnnounceSendsToGroup(t *testing.T) {
	s := securityFixture(t)
	enableTestGroupAI(t, s, "G")
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "announced reply") })
	se, err := s.session.GetCurrent("group", "G", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.RunHookTurn(context.Background(), hooks.TurnRequest{
		ParentSession: se.ID, Scope: "group", GroupID: "G", ActorID: "1", Announce: true, BatchID: "batch-announce",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := drainSent(s)
	if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "announced reply") {
		t.Fatalf("announce=true 应发送最终回复, got %v", got)
	}
}

// 钩子/DSH 唤醒轮次模型常输出 [SILENT] 表示不用说话；它是静默标记，
// 不能作为消息发到 QQ，也不能写进会话助手正文。
func TestHookTurnSilentMarkerIsNotDeliveredOrStored(t *testing.T) {
	s := securityFixture(t)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "[SILENT]") })
	se, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.RunHookTurn(context.Background(), hooks.TurnRequest{
		ParentSession: se.ID, Scope: "private", UserID: "1", ActorID: "1", BatchID: "batch-silent-marker",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply != "" {
		t.Fatalf("静默标记不应作为回复返回: %q", reply)
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("静默标记被发送到 QQ: %v", got)
	}
	stored, err := s.session.Get(se.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range stored.Messages {
		if strings.Contains(m.Content, "[SILENT]") {
			t.Fatalf("静默标记落进了会话历史: %+v", stored.Messages)
		}
	}
}

func TestHookTurnCannotSpeakThroughQQToolWhenUnannounced(t *testing.T) {
	s := securityFixture(t)
	enableTestGroupAI(t, s, "G")
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"choices": []interface{}{map[string]interface{}{"message": map[string]interface{}{
					"role": "assistant", "content": nil,
					"tool_calls": []interface{}{map[string]interface{}{
						"id": "c1", "type": "function",
						"function": map[string]interface{}{"name": "qq_send_message", "arguments": `{"message":"LEAK"}`},
					}},
				}}},
			})
			return
		}
		completeText(w, "done")
	})
	se, err := s.session.GetCurrent("group", "G", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunHookTurn(context.Background(), hooks.TurnRequest{
		ParentSession: se.ID, Scope: "group", GroupID: "G", ActorID: "3", BatchID: "batch-tool",
	}); err != nil {
		t.Fatal(err)
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("未 announce 的钩子不得通过工具发言: %v", got)
	}
}

func TestHookTurnHighRiskToolStillNeedsApproval(t *testing.T) {
	s := securityFixture(t)
	var called atomic.Bool
	tool := NewTool("test_danger", "测试高风险工具", map[string]*ToolParam{}, nil, func(ctx context.Context, args map[string]interface{}) (string, error) {
		called.Store(true)
		return "executed", nil
	})
	tool.Risk = RiskHigh
	s.AddTool(tool)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"choices": []interface{}{map[string]interface{}{"message": map[string]interface{}{
				"role": "assistant", "content": nil,
				"tool_calls": []interface{}{map[string]interface{}{
					"id": "danger-1", "type": "function",
					"function": map[string]interface{}{"name": "test_danger", "arguments": `{}`},
				}},
			}}},
		})
	})
	se, err := s.session.GetCurrent("private", "", "3", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = s.RunHookTurn(ctx, hooks.TurnRequest{
		ParentSession: se.ID, Scope: "private", UserID: "3", ActorID: "3", BatchID: "batch-approval",
	})
	if called.Load() {
		t.Fatal("钩子路径绕过了高风险审批")
	}
	got := drainSent(s)
	if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "安全审核") {
		t.Fatalf("高风险工具应进入审批而不是直接执行, sent=%v", got)
	}
}
