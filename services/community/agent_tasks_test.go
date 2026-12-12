package community

import (
	"context"
	"errors"
	"strings"
	"testing"

	schedstore "gobot/store/sched"
	"gobot/store/session"
)

func agentTaskFixture(t *testing.T, aiOn bool) (*AgentTasks, *schedstore.Store, *session.Store) {
	t.Helper()
	dir := t.TempDir()
	ss, err := schedstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	sess, err := session.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	if _, err := sess.GetCurrent("group", "G", "", ""); err != nil {
		t.Fatal(err)
	}
	return NewAgentTasks(ss, sess, func(string) bool { return aiOn }, AgentTaskLimits{PerGroupDaily: 2, GlobalDaily: 10}), ss, sess
}

func TestCommunityAgentTaskRefusedWhenGroupAIOff(t *testing.T) {
	a, st, _ := agentTaskFixture(t, false)
	_, err := a.Register(context.Background(), AgentTaskRequest{GroupID: "G", ActorID: "1", Task: "每日战报"})
	if !errors.Is(err, ErrGroupAIDisabled) {
		t.Fatalf("群 AI 关闭时必须拒绝注册, got %v", err)
	}
	list, err := st.List("group", "G", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("拒绝后不得留下任务: %+v", list)
	}
}

func TestCommunityAgentTaskIsKindAgentAndBoundToSession(t *testing.T) {
	a, st, sess := agentTaskFixture(t, true)
	se, err := sess.Lookup("group", "G", "")
	if err != nil || se == nil {
		t.Fatalf("群会话缺失: %v", err)
	}
	id, err := a.Register(context.Background(), AgentTaskRequest{
		GroupID: "G", ActorID: "owner", Task: "每日战报", Announce: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List("group", "G", "")
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	task := list[0]
	if task.Kind != "agent" || task.SessionID != se.ID || !task.Announce {
		t.Fatalf("任务未绑定 action/session: %+v", task)
	}
}

func TestCommunityAgentTaskFrequencyLimit(t *testing.T) {
	a, _, _ := agentTaskFixture(t, true)
	for i := 0; i < 2; i++ {
		if _, err := a.Register(context.Background(), AgentTaskRequest{GroupID: "G", ActorID: "1", Task: "战报"}); err != nil {
			t.Fatalf("第 %d 次注册失败: %v", i+1, err)
		}
	}
	if _, err := a.Register(context.Background(), AgentTaskRequest{GroupID: "G", ActorID: "1", Task: "战报"}); err == nil ||
		!strings.Contains(err.Error(), "上限") {
		t.Fatalf("超过每群每日上限必须拒绝, got %v", err)
	}
}

// The gateway must never copy another user's private conversation into the
// prompt. This test plants a private secret and asserts the persisted task
// text is exactly what the feature supplied.
func TestCommunityAgentTaskDoesNotCollectPrivateChat(t *testing.T) {
	a, st, sess := agentTaskFixture(t, true)
	private, err := sess.GetCurrent("private", "", "other-user", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Append(private.ID, []session.Message{{Role: "user", Content: "SECRET_PRIVATE_CHAT"}}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Register(context.Background(), AgentTaskRequest{
		GroupID: "G", ActorID: "1", Task: "统计本群今日活跃度，不包含私聊",
	}); err != nil {
		t.Fatal(err)
	}
	list, err := st.List("group", "G", "")
	if err != nil || len(list) != 1 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	if strings.Contains(list[0].Content, "SECRET_PRIVATE_CHAT") {
		t.Fatal("群娱任务把他人私聊内容采集进了提示词")
	}
	if list[0].Content != "统计本群今日活跃度，不包含私聊" {
		t.Fatalf("任务描述被意外改写: %q", list[0].Content)
	}
}

func TestCommunityStatusLineIsTruthful(t *testing.T) {
	if strings.Contains(CommunityStatusLine, "无需AI模型") {
		t.Fatalf("运行状态仍在骗人: %q", CommunityStatusLine)
	}
	if !strings.Contains(CommunityStatusLine, "配置了群娱 AI 任务时才调用") {
		t.Fatalf("运行状态未说明真实行为: %q", CommunityStatusLine)
	}
}
