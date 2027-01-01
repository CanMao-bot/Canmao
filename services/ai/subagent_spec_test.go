package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/subagent"
	workspacestore "gobot/store/workspace"
)

// subagentPromptStore 构造一个只含指定文件的最小提示词目录。
func subagentPromptStore(t *testing.T, files map[string]string) *PromptStore {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name)+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := NewPromptStore(dir, promptFallbacks(), time.Hour)
	t.Cleanup(store.Close)
	return store
}

func subagentRequest(task string, actor string) subagent.RunRequest {
	return subagent.RunRequest{
		Task:    task,
		ActorID: actor,
		Scope:   subagent.Scope{Kind: "private", UserID: actor},
	}
}

// 硬要求：子代理 system prompt 必须来自文件；文件缺失时明确报错，
// 不许静默回退到任何写死的副本。
func TestSubagentSystemPromptComesFromFileOnly(t *testing.T) {
	t.Run("from-file", func(t *testing.T) {
		s := securityFixture(t)
		s.prompts = subagentPromptStore(t, map[string]string{"subagent": "FILE-SUBAGENT-PROMPT-MARKER"})
		calls := 0
		captured := ""
		installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []Message `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Messages) > 0 {
				captured = body.Messages[0].TextContent()
			}
			calls++
			completeText(w, "结论：来自文件")
		})
		if _, err := s.runSubagentTask(context.Background(), subagentRequest("任务", "1")); err != nil {
			t.Fatal(err)
		}
		if captured != "FILE-SUBAGENT-PROMPT-MARKER" {
			t.Fatalf("system prompt 不是文件内容: %q", captured)
		}
		if calls != 1 {
			t.Fatalf("模型调用次数 = %d, want 1", calls)
		}
	})

	t.Run("preset-code", func(t *testing.T) {
		s := securityFixture(t)
		s.prompts = subagentPromptStore(t, map[string]string{
			"subagent": "SUBAGENT-PROMPT",
			"code":     "CODE-PROMPT-MARKER",
		})
		captured := ""
		installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []Message `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			captured = body.Messages[0].TextContent()
			completeText(w, "ok")
		})
		req := subagentRequest("改代码", "1")
		req.Prompt = subagent.PromptSpec{Preset: "code"}
		if _, err := s.runSubagentTask(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if captured != "CODE-PROMPT-MARKER" {
			t.Fatalf("code 预设未读取 code.md: %q", captured)
		}
	})

	t.Run("missing-file-fails-loudly", func(t *testing.T) {
		s := securityFixture(t)
		s.prompts = subagentPromptStore(t, nil)
		calls := 0
		installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
			calls++
			completeText(w, "不应被调用")
		})
		_, err := s.runSubagentTask(context.Background(), subagentRequest("任务", "1"))
		if err == nil {
			t.Fatal("提示词文件缺失时必须报错")
		}
		if !strings.Contains(err.Error(), "提示词缺失") || !strings.Contains(err.Error(), "不允许回退") {
			t.Fatalf("错误信息必须说明缺失且不回退: %v", err)
		}
		if calls != 0 {
			t.Fatalf("提示词缺失时不得发起模型调用, calls=%d", calls)
		}
	})
}

// WorkDir：只能落在发起人工作区允许根内，越界明确报错。
func TestSubagentWorkDirRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	got, err := secureSubDir(root, "sub")
	if err != nil {
		t.Fatalf("合法子目录被拒: %v", err)
	}
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	if got != filepath.Join(resolvedRoot, "sub") {
		t.Fatalf("解析结果 = %q", got)
	}
	if _, err := secureSubDir(root, filepath.Join("..", "outside")); err == nil {
		t.Fatal("相对路径越界未被拒绝")
	}
	if _, err := secureSubDir(root, outside); err == nil {
		t.Fatal("绝对路径越界未被拒绝")
	}
	if _, err := secureSubDir(root, filepath.Join("sub", "..", "..")); err == nil {
		t.Fatal("sub/../.. 越界未被拒绝")
	}
	if _, err := secureSubDir(root, "missing"); err == nil {
		t.Fatal("不存在的工作目录未被拒绝")
	}

	s := securityFixture(t)
	if _, err := s.subagentWorkDir(context.Background(), "sub"); err == nil {
		t.Fatal("工作区未启用时指定 workdir 必须失败")
	}
	ws, err := workspacestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	s.SetWorkspaces(ws)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "test"))
	dir, err := s.subagentWorkDir(ctx, "")
	if err != nil || dir == "" {
		t.Fatalf("默认工作目录应解析为发起人工作区: dir=%q err=%v", dir, err)
	}
	if _, err := s.subagentWorkDir(ctx, ".."); err == nil {
		t.Fatal("相对越界未拒绝")
	}
}

// WorkDir 必须真的进入执行上下文，供 run_command 等工具取默认目录。
func TestSubagentWorkDirReachesToolContext(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	ws, err := workspacestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	s.SetWorkspaces(ws)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "test"))
	root, err := s.subagentWorkDir(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// B23：显式指定的空目录一律拒绝派发，所以这里放一个真实文件。
	if err := os.WriteFile(filepath.Join(root, "sub", "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	want, err := s.subagentWorkDir(ctx, "sub")
	if err != nil {
		t.Fatal(err)
	}

	seen := ""
	s.AddTool(NewTool("workspace_read", "test", nil, nil, func(ctx context.Context, _ map[string]interface{}) (string, error) {
		seen = WorkDirFromContext(ctx)
		return "ok", nil
	}))
	modelCalls := 0
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		modelCalls++
		if modelCalls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{callFor("workspace_read", `{}`, "read")}},
			}}})
			return
		}
		completeText(w, "done")
	})

	req := subagentRequest("读一下", "1")
	req.WorkDir = "sub"
	if _, err := s.runSubagentTask(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if seen != want {
		t.Fatalf("工具上下文 workdir = %q, want %q", seen, want)
	}
}

// Model / Thinking 属于成本与能力入口：普通用户不能指定，主人可以，
// 且必须真的进入模型请求体。
func TestSubagentModelThinkingOverride(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)

	type request struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		Thinking        *struct {
			Type string `json:"type"`
		} `json:"thinking"`
	}
	captured := request{}
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		completeText(w, "ok")
	})

	req := subagentRequest("任务", "3")
	req.Model = "cheap-model"
	if _, err := s.runSubagentTask(context.Background(), req); err == nil || !strings.Contains(err.Error(), "仅主人") {
		t.Fatalf("普通用户指定模型必须被拒绝, err=%v", err)
	}

	req = subagentRequest("任务", "1")
	req.Model = "override-model"
	req.Thinking = "high"
	if _, err := s.runSubagentTask(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if captured.Model != "override-model" || captured.ReasoningEffort != "high" {
		t.Fatalf("模型/思考未进入请求: %+v", captured)
	}

	captured = request{}
	req = subagentRequest("任务", "1")
	req.Thinking = "off"
	if _, err := s.runSubagentTask(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if captured.Thinking == nil || captured.Thinking.Type != "disabled" {
		t.Fatalf("thinking=off 未进入请求: %+v", captured)
	}

	captured = request{}
	req = subagentRequest("任务", "1")
	req.Thinking = "on"
	if _, err := s.runSubagentTask(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if captured.Thinking == nil || captured.Thinking.Type != "enabled" {
		t.Fatalf("thinking=on 未进入请求: %+v", captured)
	}
}

// B14 证据：子代理路径的调用进入同一个 usage recorder，且新增的 Model
// 覆盖落到统计的 model 维度上。
func TestSubagentUsageCarriesSessionAndModelOverride(t *testing.T) {
	s := securityFixture(t)
	useRepoPrompts(t, s)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) { completeText(w, "ok") })
	ses, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	recorder, events := collectUsage(t, s.client)

	req := subagentRequest("统计任务", "1")
	req.Model = "override-model"
	if _, err := s.runSubagentTask(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	recorder.close()
	if len(*events) != 1 {
		t.Fatalf("usage events = %+v", *events)
	}
	e := (*events)[0]
	if e.SessionID != ses.ID || e.Model != "override-model" || e.Mode != ModeWork {
		t.Fatalf("子代理调用未按会话/模型入库: %+v", e)
	}
}
