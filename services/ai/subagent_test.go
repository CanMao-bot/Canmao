package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/subagent"
	"gobot/store/session"
)

// startServiceSubagents 启动 ai.Service 自带的子代理调度循环。
func startServiceSubagents(t *testing.T, s *Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.subagents.Start(ctx)
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = s.subagents.Stop(stopCtx)
		cancel()
	})
}

func taskIDFrom(text string) string {
	const marker = "task_id="
	i := strings.Index(text, marker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	for j, r := range rest {
		if r == ' ' || r == '\n' || r == '\t' {
			return rest[:j]
		}
	}
	return rest
}

func hasTool(tools []Tool, name string) bool {
	for _, tool := range tools {
		if tool.Function.Name == name {
			return true
		}
	}
	return false
}

// useRepoPrompts 让走真实 runner 的子代理测试使用仓库 prompts/ 目录。
// B18 起子代理提示词必须来自文件；测试不能再依赖进程 cwd 下的兜底。
func useRepoPrompts(t *testing.T, s *Service) {
	t.Helper()
	store := NewPromptStore(filepath.Join("..", "..", "prompts"), promptFallbacks(), time.Hour)
	t.Cleanup(store.Close)
	s.prompts = store
}

// 硬线 1：background=true 时 spawn 立刻返回；子代理跑模型时主会话的模型调用
// 不被占用（不存在共享调用槽）。
func TestBackgroundSpawnReturnsImmediatelyAndMainModelCallIsNotBlocked(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)

	childSeen := make(chan struct{}, 1)
	release := make(chan struct{})
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].TextContent(), "MAIN-CALL") {
			completeText(w, "main-ok")
			return
		}
		select {
		case childSeen <- struct{}{}:
		default:
		}
		<-release
		completeText(w, "子代理结论：构建通过")
	})

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "跑一遍构建"))
	startedAt := time.Now()
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "跑一遍完整构建并报告失败原因",
		"background": true,
	})
	elapsed := time.Since(startedAt)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("background spawn 应立刻返回，实际耗时 %s", elapsed)
	}
	id := taskIDFrom(out)
	if id == "" {
		t.Fatalf("返回里没有 task_id: %s", out)
	}

	select {
	case <-childSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("子代理没有开始执行")
	}

	// 子代理还卡在模型调用里时，主会话自己的模型调用必须能正常完成。
	mainStarted := time.Now()
	msg, err := s.client.Complete(context.Background(), []Message{{Role: "user", Content: "MAIN-CALL"}}, nil)
	if err != nil || msg.TextContent() != "main-ok" {
		t.Fatalf("主会话模型调用被拖住: msg=%v err=%v", msg, err)
	}
	if d := time.Since(mainStarted); d > time.Second {
		t.Fatalf("主会话模型调用耗时 %s，疑似与子代理共享调用槽", d)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, err := s.subagents.Check(id)
		if err == nil && snap.Status == subagent.StatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("子代理未在预期时间内完成: %+v err=%v", snap, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// 硬线 2：子代理的模型请求只有 system + user 两条，不含主会话历史。
func TestSubagentContextExcludesMainSessionHistory(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	startServiceSubagents(t, s)

	// 主会话里塞 20 条带标记的历史消息。
	ses, err := s.session.Create("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	var history []session.Message
	for i := 0; i < 20; i++ {
		history = append(history, session.Message{Role: "user", Content: "MAIN-HISTORY-SECRET-" + string(rune('a'+i))})
	}
	if err := s.session.Append(ses.ID, history, 100); err != nil {
		t.Fatal(err)
	}

	captured := make(chan []Message, 1)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		select {
		case captured <- req.Messages:
		default:
		}
		completeText(w, "结论：上下文是干净的")
	})

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "分析任务"))
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":    "分析 E2E 失败原因 TASK-MARKER",
		"summary": "摘要 SUMMARY-MARKER",
	})
	if err != nil {
		t.Fatal(err)
	}
	if taskIDFrom(out) == "" {
		t.Fatalf("没有 task_id: %s", out)
	}

	var got []Message
	select {
	case got = <-captured:
	case <-time.After(2 * time.Second):
		t.Fatal("子代理没有发出模型请求")
	}
	if len(got) != 2 {
		t.Fatalf("子代理上下文应只有 system+user 两条，实际 %d 条", len(got))
	}
	if got[0].Role != "system" || got[1].Role != "user" {
		t.Fatalf("上下文角色不对: %s/%s", got[0].Role, got[1].Role)
	}
	user := got[1].TextContent()
	if !strings.Contains(user, "TASK-MARKER") || !strings.Contains(user, "SUMMARY-MARKER") {
		t.Fatalf("任务或显式摘要丢失: %s", user)
	}
	body, _ := json.Marshal(got)
	if strings.Contains(string(body), "MAIN-HISTORY-SECRET") {
		t.Fatal("子代理请求里出现了主会话历史")
	}
	if len(got) >= 20 {
		t.Fatalf("子代理上下文条数(%d)没有明显小于主会话(20)", len(got))
	}
}

// 硬线 3：子代理拿不到消息/群管/审批/再 spawn 类工具；白名单内工具可用。
func TestSubagentToolWhitelist(t *testing.T) {
	s := securityFixture(t)
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) { return "ran", nil }))

	tools := s.subagentToolSet(subagent.TaskModeNormal)
	for _, name := range []string{"qq_send_message", "send_group_message", "send_multiple_messages",
		"group_ban", "group_kick", "group_set_card", "group_set_name", "schedule_task",
		"ask_user", "qq_call_api", "opencode_task", "spawn_subagent"} {
		if hasTool(tools, name) {
			t.Fatalf("子代理工具集不应包含 %s", name)
		}
	}
	if !hasTool(tools, "run_command") {
		t.Fatal("白名单里的 run_command 应可用")
	}

	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "执行任务"))
	ctx = context.WithValue(ctx, toolSetKey{}, tools)
	ctx = context.WithValue(ctx, exactToolSetKey{}, true)
	for _, name := range []string{"qq_send_message", "send_group_message", "group_ban", "spawn_subagent", "schedule_task"} {
		result := s.executeTool(ctx, callFor(name, `{}`, "forbidden-"+name))
		if !strings.Contains(result, "未知工具") {
			t.Fatalf("%s 应被拒绝，实际: %s", name, result)
		}
	}
	if result := s.executeTool(ctx, callFor("run_command", `{"command":"echo hi"}`, "allowed")); result != "ran" {
		t.Fatalf("白名单工具应能执行，实际: %s", result)
	}
}

// 深度限制：子代理里再 spawn 直接被拒。
func TestSpawnFromSubagentIsRejectedByDepth(t *testing.T) {
	s := securityFixture(t)
	startServiceSubagents(t, s)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "子代理任务"))
	ctx = context.WithValue(ctx, subagentDepthKey{}, 1)
	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{"task": "再开一个子代理", "background": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "已拒绝") {
		t.Fatalf("子代理再 spawn 应被拒绝，实际: %s", out)
	}
}
