package ai

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobot/services/subagent"
	schedstore "gobot/store/sched"
	"gobot/store/usage"
)

func TestScheduledSubagentUsesAuxSchedCategory(t *testing.T) {
	s := securityFixture(t)
	// 子代理预设必须从真实文件读取，B18 不允许内置兜底。
	s.prompts = NewPromptStore(filepath.Join("..", "..", "prompts"), promptFallbacks(), time.Hour)
	t.Cleanup(s.prompts.Close)
	st := attachTestUsage(t, s)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "done") })
	ctx, cancel := context.WithCancel(context.Background())
	s.subagents.Start(ctx)
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		_ = s.subagents.Stop(stopCtx)
		cancel()
	})
	se, err := s.session.GetCurrent("private", "", "3", "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.SpawnScheduledAgent(context.Background(), &schedstore.Task{
		Kind: "agent", Content: "生成一份报告", Scope: "private", UserID: "3",
		SessionID: se.ID, ActorID: "3",
	})
	if err != nil {
		t.Fatal(err)
	}
	done, ok := s.subagents.Wait(context.Background(), id, 5*time.Second)
	if !ok || done.Status != subagent.StatusSucceeded {
		t.Fatalf("定时子代理未成功: %+v ok=%v", done, ok)
	}
	s.CloseUsage()
	rows, err := st.Query(context.Background(), 0, time.Now().Add(time.Hour).Unix(), usage.ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.Key == "aux:sched" && r.Calls > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("定时子代理未写入 aux:sched 桶: %+v", rows)
	}
}

func TestScheduledAgentRefusesGroupWithAIOff(t *testing.T) {
	s := securityFixture(t)
	se, err := s.session.GetCurrent("group", "OFF", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SpawnScheduledAgent(context.Background(), &schedstore.Task{
		Kind: "agent", Content: "report", Scope: "group", GroupID: "OFF",
		SessionID: se.ID, ActorID: "1",
	})
	if err == nil || !strings.Contains(err.Error(), "本群 AI") {
		t.Fatalf("群 AI 关闭时必须拒绝触发, got %v", err)
	}
}
