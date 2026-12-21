package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gobot/store/group"
	"gobot/store/provider"
)

const canonicalModel = "deepseek-ai/DeepSeek-V4.1-Flash"

func setupModelCommandFixture(t *testing.T, ids []string) (*Service, *provider.Store, *group.Store) {
	t.Helper()
	s := securityFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		data := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			data = append(data, map[string]string{"id": id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	ps, err := provider.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Save(&provider.Data{Current: "p", Providers: []provider.Provider{{Name: "p", BaseURL: server.URL, APIKey: "k", Model: "old-model"}}}); err != nil {
		t.Fatal(err)
	}
	s.SetProviderStore(ps)
	gs, err := group.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.models.SetGroupStore(gs)
	return s, ps, gs
}

func TestSwitchModelCommandCanonicalizesCase(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel, "qwen3.8-flash"})
	ev := securityEvent("1", "", "/model deepseek-ai/deepseek-v4.1-flash")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model 未被处理")
	}
	out := nextReply(t, s)
	if !strings.Contains(out, "已设置全局默认模型 "+canonicalModel) {
		t.Fatalf("回复未对齐规范大小写: %s", out)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != canonicalModel {
		t.Fatalf("持久化模型 = %q, want %q", d.Providers[0].Model, canonicalModel)
	}
	if got := s.models.Current(); got != canonicalModel {
		t.Fatalf("Current() = %q, want %q", got, canonicalModel)
	}
}

func TestGroupModelCommandCanonicalizesCase(t *testing.T) {
	s, _, gs := setupModelCommandFixture(t, []string{canonicalModel})
	ev := securityEvent("1", "", "/model group master deepseek-ai/deepseek-v4.1-flash")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model group 未被处理")
	}
	out := nextReply(t, s)
	if !strings.Contains(out, "设置默认模型 "+canonicalModel) {
		t.Fatalf("回复未对齐规范大小写: %s", out)
	}
	m, err := gs.Load()
	if err != nil {
		t.Fatal(err)
	}
	if m.Master != canonicalModel {
		t.Fatalf("持久化 Master = %q, want %q", m.Master, canonicalModel)
	}
	if got := s.models.ModelForLevel(levelMaster); got != canonicalModel {
		t.Fatalf("ModelForLevel(master) = %q, want %q", got, canonicalModel)
	}
}

func TestResolveModelID(t *testing.T) {
	s, _, _ := setupModelCommandFixture(t, []string{canonicalModel, "qwen3.8-flash"})
	if _, err := s.models.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in    string
		want  string
		found bool
	}{
		{canonicalModel, canonicalModel, true},
		{"deepseek-ai/deepseek-v4.1-flash", canonicalModel, true},
		{"DEEPSEEK-AI/DEEPSEEK-V4.1-FLASH", canonicalModel, true},
		{"unknown-model", "unknown-model", false},
	}
	for _, c := range cases {
		got, ok := s.models.ResolveModelID(c.in)
		if got != c.want || ok != c.found {
			t.Errorf("ResolveModelID(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.found)
		}
	}
}

func TestSetCurrentModelDirectCanonicalizesCase(t *testing.T) {
	s, ps, _ := setupModelCommandFixture(t, []string{canonicalModel})
	if _, err := s.models.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.models.SetCurrentModel("deepseek-ai/deepseek-v4.1-flash"); err != nil {
		t.Fatal(err)
	}
	d, err := ps.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Model != canonicalModel {
		t.Fatalf("持久化模型 = %q, want %q", d.Providers[0].Model, canonicalModel)
	}
}
