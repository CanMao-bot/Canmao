package dshbridge

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
	"gobot/services/ai"
	hooksvc "gobot/services/hooks"
	"gobot/store/perm"
	"gobot/store/session"
)

type fakeRunner struct {
	mu   sync.Mutex
	reqs []hooksvc.TurnRequest
	ch   chan hooksvc.TurnRequest
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{ch: make(chan hooksvc.TurnRequest, 8)}
}

func (f *fakeRunner) RunHookTurn(_ context.Context, req hooksvc.TurnRequest) (string, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	select {
	case f.ch <- req:
	default:
	}
	return "ok", nil
}

func testService(t *testing.T, dshURL string, runner TurnRunner) (*Service, *core.Bot, *session.Store, string) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	bot := &core.Bot{Cfg: &core.Config{Bot: core.BotConfig{MasterID: "master", AdminIDs: []string{"admin"}}}}
	permStore, err := perm.New(dir)
	if err != nil {
		t.Fatalf("perm.New: %v", err)
	}
	t.Cleanup(func() { _ = permStore.Close() })
	sessStore, err := session.New(dir)
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	t.Cleanup(func() { _ = sessStore.Close() })
	svc, err := New(Options{
		ListenAddr: "127.0.0.1:0",
		DSHURL:     dshURL,
		TokenFile:  tokenFile,
		DataDir:    dir,
		Bot:        bot,
		Perm:       permStore,
		Sessions:   sessStore,
		Runner:     runner,
		Timeout:    5 * time.Second,
		Logf:       func(string, ...interface{}) {},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc, bot, sessStore, tokenFile
}

func findTool(t *testing.T, tools []ai.Tool, name string) ai.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Function.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %s not found", name)
	return ai.Tool{}
}

func TestEnsureTokenFileCreatesAndReuses(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nested", "token")
	first, err := ensureTokenFile(file)
	if err != nil {
		t.Fatalf("ensureTokenFile: %v", err)
	}
	if len(first) < 32 {
		t.Fatalf("token too short: %q", first)
	}
	second, err := ensureTokenFile(file)
	if err != nil {
		t.Fatalf("ensureTokenFile second: %v", err)
	}
	if first != second {
		t.Fatalf("token changed between calls")
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if info.Size() == 0 {
		t.Fatalf("token file is empty")
	}
}

func TestClientSendsAuthAndCallerHeaders(t *testing.T) {
	var gotAuth, gotActor, gotRole, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotActor = r.Header.Get("X-Canmao-Actor")
		gotRole = r.Header.Get("X-Canmao-Role")
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"ok":true,"data":{"items":[{"sessionId":"s1","running":true}],"count":1}}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient(server.URL, tokenFile, "", 5*time.Second)
	list, err := client.ListSessions(context.Background(), Caller{Actor: "master", Role: "master"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotActor != "master" || gotRole != "master" {
		t.Fatalf("caller headers = %q/%q", gotActor, gotRole)
	}
	if gotPath != "/v1/sessions" {
		t.Fatalf("path = %q", gotPath)
	}
	if len(list.Items) != 1 || list.Items[0].SessionID != "s1" || !list.Items[0].Running {
		t.Fatalf("unexpected list: %+v", list)
	}
}

func TestClientUsesEndpointFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"plugin":"canmao-bridge"}}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	endpointFile := filepath.Join(dir, "endpoint.json")
	if err := os.WriteFile(endpointFile, []byte(`{"url":"`+server.URL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient("http://127.0.0.1:1", tokenFile, endpointFile, 5*time.Second)
	if client.base() != server.URL {
		t.Fatalf("base = %q, want %q", client.base(), server.URL)
	}
	if _, err := client.Health(context.Background(), Caller{Actor: "admin", Role: "admin"}); err != nil {
		t.Fatalf("Health through endpoint file: %v", err)
	}
}

func TestClientSurfacesAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"forbidden","message":"only master or admin callers may control DSH"}}`))
	}))
	defer server.Close()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient(server.URL, tokenFile, "", 5*time.Second)
	_, err := client.ListSessions(context.Background(), Caller{Actor: "x", Role: "master"})
	if err == nil {
		t.Fatal("expected error")
	}
	var apiErr *APIError
	if !asAPIError(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.Code != "forbidden" || apiErr.Status != http.StatusForbidden {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
}

func asAPIError(err error, target **APIError) bool {
	apiErr, ok := err.(*APIError)
	if ok {
		*target = apiErr
	}
	return ok
}

func TestToolsRequireMasterOrAdmin(t *testing.T) {
	var seenRoles []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRoles = append(seenRoles, r.Header.Get("X-Canmao-Role"))
		_, _ = w.Write([]byte(`{"ok":true,"data":{"items":[],"count":0}}`))
	}))
	defer server.Close()

	svc, _, _, _ := testService(t, server.URL, nil)
	listTool := findTool(t, svc.Tools(), "dsh_list_sessions")

	memberCtx := core.WithEvent(context.Background(), &core.Event{Type: "message", DetailType: "private", UserID: "member"})
	if err := listTool.Authorize(memberCtx, nil); err == nil {
		t.Fatal("member must be denied")
	}
	if out, _ := listTool.Callback(memberCtx, nil); !strings.Contains(out, "仅主人或管理员") {
		t.Fatalf("member callback output = %q", out)
	}

	noEventCtx := context.Background()
	if err := listTool.Authorize(noEventCtx, nil); err == nil {
		t.Fatal("missing event must be denied")
	}

	adminCtx := core.WithEvent(context.Background(), &core.Event{Type: "message", DetailType: "private", UserID: "admin"})
	if err := listTool.Authorize(adminCtx, nil); err != nil {
		t.Fatalf("admin denied: %v", err)
	}
	if out, _ := listTool.Callback(adminCtx, nil); !strings.Contains(out, `"items"`) {
		t.Fatalf("admin callback output = %q", out)
	}

	masterCtx := core.WithEvent(context.Background(), &core.Event{Type: "message", DetailType: "private", UserID: "master"})
	if err := listTool.Authorize(masterCtx, nil); err != nil {
		t.Fatalf("master denied: %v", err)
	}
	if out, _ := listTool.Callback(masterCtx, nil); !strings.Contains(out, `"items"`) {
		t.Fatalf("master callback output = %q", out)
	}
	if len(seenRoles) != 2 || seenRoles[0] != "admin" || seenRoles[1] != "master" {
		t.Fatalf("roles sent to DSH = %v", seenRoles)
	}
}

func TestCreateSessionLinksCanmaoSessionAndWakesIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sessions" && r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"ok":true,"data":{"sessionId":"dsh-1","title":"demo","running":false,"active":true,"model":{"provider":"p","model":"m","reasoningEffort":"max"},"teamEnabled":true,"permissionPreset":"danger-full-access","watched":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer server.Close()

	runner := newFakeRunner()
	svc, _, sessStore, tokenFile := testService(t, server.URL, runner)
	se, err := sessStore.GetCurrent("private", "", "master", "canmao-session")
	if err != nil {
		t.Fatalf("GetCurrent: %v", err)
	}
	ctx := core.WithEvent(context.Background(), &core.Event{Type: "message", DetailType: "private", UserID: "master"})
	ctx = core.WithUsageSession(ctx, se.ID)

	createTool := findTool(t, svc.Tools(), "dsh_create_session")
	out, err := createTool.Callback(ctx, map[string]interface{}{
		"title":             "demo",
		"model":             "m",
		"provider":          "p",
		"reasoning_effort":  "max",
		"team_enabled":      true,
		"permission_preset": "danger-full-access",
		"prompt":            "do the thing",
		"watch":             true,
	})
	if err != nil {
		t.Fatalf("create callback: %v", err)
	}
	if !strings.Contains(out, "dsh-1") {
		t.Fatalf("create output = %q", out)
	}

	// Link must be persisted and point at the Canmao session.
	link, ok := svc.links.get("dsh-1")
	if !ok {
		t.Fatal("link for dsh-1 was not saved")
	}
	if link.ParentSession != se.ID || link.Scope != "private" || link.ActorID != "master" {
		t.Fatalf("unexpected link: %+v", link)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(tokenFile), "links.json")); err != nil {
		t.Fatalf("links.json missing: %v", err)
	}

	// A second service instance loads the persisted link.
	reloaded, err := loadLinks(filepath.Join(filepath.Dir(tokenFile), "links.json"))
	if err != nil {
		t.Fatalf("loadLinks: %v", err)
	}
	if got, ok := reloaded.get("dsh-1"); !ok || got.ParentSession != se.ID {
		t.Fatalf("reloaded link = %+v ok=%v", got, ok)
	}

	if err := svc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Close()
	token, err := readTokenFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"event":"dsh.task.completed","version":1,"sessionId":"dsh-1","title":"demo","status":"completed","turn":2,"output":"done!"}`
	req, err := http.NewRequest(http.MethodPost, "http://"+svc.Addr()+"/v1/dsh/wake", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wake POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wake status = %d", resp.StatusCode)
	}

	select {
	case got := <-runner.ch:
		if got.ParentSession != se.ID {
			t.Fatalf("wake parent session = %d, want %d", got.ParentSession, se.ID)
		}
		if got.Scope != "private" || got.ActorID != "master" {
			t.Fatalf("wake scope/actor = %+v", got)
		}
		if !got.Announce {
			t.Fatal("wake must keep all tools (Announce=true)")
		}
		if len(got.Events) != 1 || got.Events[0].TaskID != "dsh-1" || got.Events[0].Event != "finished" {
			t.Fatalf("wake events = %+v", got.Events)
		}
		if !strings.Contains(got.Events[0].Payload, "done!") {
			t.Fatalf("wake payload missing output: %q", got.Events[0].Payload)
		}
		if got.UsageCategory != "aux:dsh" {
			t.Fatalf("usage category = %q", got.UsageCategory)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runner was not called for wake")
	}

	// Duplicate delivery of the same turn is dropped.
	req2, _ := http.NewRequest(http.MethodPost, "http://"+svc.Addr()+"/v1/dsh/wake", bytes.NewBufferString(body))
	req2.Header.Set("Authorization", "Bearer "+token)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	select {
	case got := <-runner.ch:
		t.Fatalf("duplicate wake triggered another turn: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestWakeRejectsBadToken(t *testing.T) {
	runner := newFakeRunner()
	svc, _, _, _ := testService(t, "http://127.0.0.1:1", runner)
	if err := svc.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer svc.Close()
	req, _ := http.NewRequest(http.MethodPost, "http://"+svc.Addr()+"/v1/dsh/wake", bytes.NewBufferString(`{"sessionId":"x"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	select {
	case got := <-runner.ch:
		t.Fatalf("unauthorized wake ran: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestWakeFallsBackToMasterPrivateSession(t *testing.T) {
	runner := newFakeRunner()
	svc, _, sessStore, tokenFile := testService(t, "http://127.0.0.1:1", runner)
	se, err := sessStore.GetCurrent("private", "", "master", "master-private")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(); err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	token, err := readTokenFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"event":"dsh.task.completed","sessionId":"unlinked","status":"error","turn":1,"output":"boom"}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+svc.Addr()+"/v1/dsh/wake", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case got := <-runner.ch:
		if got.ParentSession != se.ID || got.Scope != "private" || got.ActorID != "master" {
			t.Fatalf("fallback wake = %+v", got)
		}
		if got.Events[0].Event != "failed" {
			t.Fatalf("event = %q, want failed", got.Events[0].Event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fallback wake was not delivered")
	}
}

func TestWakeSummaryAndEventMapping(t *testing.T) {
	cases := map[string]string{
		"completed":   "finished",
		"aborted":     "cancelled",
		"interrupted": "cancelled",
		"error":       "failed",
		"blocked":     "failed",
		"max-tokens":  "failed",
		"weird":       "finished",
	}
	for status, want := range cases {
		if got := hookEventName(status); got != want {
			t.Errorf("hookEventName(%q) = %q, want %q", status, got, want)
		}
	}
	summary := wakeSummary(WakePayload{
		SessionID: "s1", Title: "t", Status: "completed", Turn: 3, Cwd: "/work",
		Output: strings.Repeat("a", 5000),
	})
	if !strings.Contains(summary, "DSH（DeepSeek Harness）") || !strings.Contains(summary, "s1") {
		t.Fatalf("summary missing header: %q", summary[:80])
	}
	if !strings.Contains(summary, "已截断") {
		t.Fatal("long output should be truncated")
	}
}

func TestHandleWakeRejectsInvalidJSON(t *testing.T) {
	runner := newFakeRunner()
	svc, _, _, tokenFile := testService(t, "http://127.0.0.1:1", runner)
	if err := svc.Start(); err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	token, _ := readTokenFile(tokenFile)
	req, _ := http.NewRequest(http.MethodPost, "http://"+svc.Addr()+"/v1/dsh/wake", bytes.NewBufferString("not-json"))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}
