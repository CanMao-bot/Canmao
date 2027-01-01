package ai

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gobot/core"
	"gobot/services/skill"
	"gobot/store/session"
)

func TestSkillToolsRiskClassification(t *testing.T) {
	s := securityFixture(t)
	workshop := findTool(t, s, "skill_workshop")
	cloud := findTool(t, s, "skill_cloud")
	if workshop.Risk != RiskLow || cloud.Risk != RiskLow {
		t.Fatalf("基础风险应为 low: workshop=%v cloud=%v", workshop.Risk, cloud.Risk)
	}
	cases := []struct {
		tool Tool
		args map[string]interface{}
		want RiskLevel
		key  string
	}{
		{workshop, map[string]interface{}{"action": "list"}, RiskLow, "skill_workshop/list"},
		{workshop, map[string]interface{}{"action": "view"}, RiskLow, "skill_workshop/view"},
		{workshop, map[string]interface{}{"action": "history"}, RiskLow, "skill_workshop/history"},
		{workshop, map[string]interface{}{"action": "create"}, RiskHigh, "skill_workshop/create"},
		{workshop, map[string]interface{}{"action": "update"}, RiskHigh, "skill_workshop/update"},
		{workshop, map[string]interface{}{"action": "delete"}, RiskHigh, "skill_workshop/delete"},
		{workshop, map[string]interface{}{"action": "restore"}, RiskHigh, "skill_workshop/restore"},
		{cloud, map[string]interface{}{"action": "search"}, RiskLow, "skill_cloud/search"},
		{cloud, map[string]interface{}{"action": "inspect"}, RiskLow, "skill_cloud/inspect"},
		{cloud, map[string]interface{}{"action": "install"}, RiskHigh, "skill_cloud/install"},
		{cloud, map[string]interface{}{"action": "update"}, RiskHigh, "skill_cloud/update"},
	}
	for _, c := range cases {
		got, key := riskForToolCall(c.tool, c.args)
		if got != c.want || key != c.key {
			t.Errorf("%s riskForToolCall(%v) = (%v,%s), want (%v,%s)", c.tool.Function.Name, c.args, got, key, c.want, c.key)
		}
	}
}

func TestSkillWorkshopToolLifecycle(t *testing.T) {
	s := securityFixture(t)
	mgr, err := skill.NewManager(t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSkillManager(mgr)
	tool := findTool(t, s, "skill_workshop")
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	call := func(args map[string]interface{}) string {
		t.Helper()
		out, err := tool.Callback(ctx, args)
		if err != nil {
			t.Fatalf("callback(%v): %v", args, err)
		}
		return out
	}
	if out := call(map[string]interface{}{"action": "create", "name": "deploy-check", "description": "部署前检查", "content": "## 步骤\n1. 跑测试"}); !strings.Contains(out, "已创建技能 deploy-check") {
		t.Fatalf("create = %q", out)
	}
	if out := call(map[string]interface{}{"action": "list"}); !strings.Contains(out, "deploy-check") || !strings.Contains(out, "learned") {
		t.Fatalf("list = %q", out)
	}
	if out := call(map[string]interface{}{"action": "view", "name": "deploy-check"}); !strings.Contains(out, "跑测试") {
		t.Fatalf("view = %q", out)
	}
	if out := call(map[string]interface{}{"action": "update", "name": "deploy-check", "content": "## 步骤\n1. 发布"}); !strings.Contains(out, "v2") {
		t.Fatalf("update = %q", out)
	}
	if out := call(map[string]interface{}{"action": "history", "name": "deploy-check"}); !strings.Contains(out, "v1") || !strings.Contains(out, "v2") {
		t.Fatalf("history = %q", out)
	}
	if out := call(map[string]interface{}{"action": "restore", "name": "deploy-check", "version": 1}); !strings.Contains(out, "v3") {
		t.Fatalf("restore = %q", out)
	}
	if sk, ok := mgr.Get("deploy-check"); !ok || !strings.Contains(sk.Content, "跑测试") || sk.Version != 3 {
		t.Fatalf("恢复后的技能不对: %+v ok=%v", sk, ok)
	}
	if out := call(map[string]interface{}{"action": "delete", "name": "deploy-check"}); !strings.Contains(out, "已删除") {
		t.Fatalf("delete = %q", out)
	}
	if _, ok := mgr.Get("deploy-check"); ok {
		t.Fatal("删除后技能仍存在")
	}
}

func skillTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSkillCloudToolSearchInspectInstallUpdate(t *testing.T) {
	var mu sync.Mutex
	version := "1.0.0"
	body := "Use demo v1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{{"slug": "demo", "displayName": "Demo", "summary": "demo skill", "ownerHandle": "alice"}}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/skills/") && strings.HasSuffix(r.URL.Path, "/verify"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "decision": "pass", "reasons": []string{}, "version": version, "publisherHandle": "alice", "security": map[string]interface{}{"status": "clean", "passed": true, "summary": "clean audit"}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/skills/"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"skill": map[string]interface{}{"slug": "demo", "displayName": "Demo", "summary": "demo skill"}, "latestVersion": map[string]interface{}{"version": version}, "owner": map[string]interface{}{"handle": "alice"}})
		case r.URL.Path == "/api/v1/download":
			if r.URL.Query().Get("version") != version {
				http.Error(w, "version mismatch", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(skillTestZip(t, map[string]string{"SKILL.md": fmt.Sprintf("---\nname: demo\ndescription: Demo skill\n---\n\n%s\n", body)}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := securityFixture(t)
	registry := skill.NewRegistry(skill.RegistryConfig{BaseURL: srv.URL})
	mgr, err := skill.NewManager(t.TempDir(), t.TempDir(), registry)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSkillManager(mgr)
	tool := findTool(t, s, "skill_cloud")
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))
	call := func(args map[string]interface{}) string {
		t.Helper()
		out, err := tool.Callback(ctx, args)
		if err != nil {
			t.Fatalf("callback(%v): %v", args, err)
		}
		return out
	}
	if out := call(map[string]interface{}{"action": "search", "query": "demo"}); !strings.Contains(out, "alice/demo") {
		t.Fatalf("search = %q", out)
	}
	if out := call(map[string]interface{}{"action": "inspect", "slug": "demo"}); !strings.Contains(out, "远程审计通过") || !strings.Contains(out, "ok=true") {
		t.Fatalf("inspect = %q", out)
	}
	if out := call(map[string]interface{}{"action": "install", "slug": "demo"}); !strings.Contains(out, "已安装云技能 demo") {
		t.Fatalf("install = %q", out)
	}
	if sk, ok := mgr.Get("demo"); !ok || sk.Origin != "cloud" || !strings.Contains(sk.Content, "Use demo v1") {
		t.Fatalf("安装后的技能不对: %+v ok=%v", sk, ok)
	}
	mu.Lock()
	version = "1.1.0"
	body = "Use demo v2"
	mu.Unlock()
	if out := call(map[string]interface{}{"action": "update", "name": "demo"}); !strings.Contains(out, "1.1.0") {
		t.Fatalf("update = %q", out)
	}
	if sk, ok := mgr.Get("demo"); !ok || sk.Version != 2 || !strings.Contains(sk.Content, "Use demo v2") {
		t.Fatalf("更新后的技能不对: %+v ok=%v", sk, ok)
	}
}

func TestSystemPromptUsesLiveSkillManager(t *testing.T) {
	s := securityFixture(t)
	mgr, err := skill.NewManager(t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Create("live-skill", "动态技能", "LIVE-BODY-1"); err != nil {
		t.Fatal(err)
	}
	s.SetSkillManager(mgr)
	prompt := s.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt, "=== 可用技能 (Skills) ===") || !strings.Contains(prompt, "live-skill") || !strings.Contains(prompt, "LIVE-BODY-1") {
		t.Fatalf("system prompt 未注入技能: %s", prompt)
	}
	if _, err := mgr.Update("live-skill", "", "LIVE-BODY-2"); err != nil {
		t.Fatal(err)
	}
	prompt2 := s.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
	if !strings.Contains(prompt2, "LIVE-BODY-2") || strings.Contains(prompt2, "LIVE-BODY-1") {
		t.Fatalf("更新后 system prompt 未实时反映: %s", prompt2)
	}
}
