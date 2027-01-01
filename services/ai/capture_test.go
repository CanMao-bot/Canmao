package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
)

func TestCapturePixelsReachAgentWithoutEnteringHistory(t *testing.T) {
	s := securityFixture(t)
	dir := t.TempDir()
	s.SetFileSaver(func(ctx context.Context, name string, data []byte) (string, error) {
		if core.EventFrom(ctx).UserID != "1" || name != "capture.png" {
			t.Fatal("lost conversation identity")
		}
		return filepath.Join(dir, name), nil
	})
	requests := make(chan visionRequest, 2)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req visionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		requests <- req
		if len(req.Messages) > 1 {
			completeText(w, "已查看截图")
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"capture","type":"function","function":{"name":"capture_fixture","arguments":"{}"}}]}}]}`))
	})
	tool := NewTool("capture_fixture", "fixture", nil, nil, func(ctx context.Context, args map[string]interface{}) (string, error) {
		return s.SaveToolImage(ctx, "capture.png", []byte("PNG fixture"), false)
	})
	tool.Risk = RiskLow
	s.AddTool(tool)
	ev := securityEvent("1", "", "截图")
	result, err := s.runAgent(context.Background(), []Message{NewTextMessage("user", "截图")}, ev)
	if err != nil || result != "已查看截图" || len(requests) != 2 {
		t.Fatal(result, err)
	}
	<-requests
	req := <-requests
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" || !strings.Contains(string(last.Content), "data:image/png;base64,") {
		t.Fatal("pixels missing from tool followup")
	}
	if strings.Contains(string(req.Messages[len(req.Messages)-2].Content), "base64,") {
		t.Fatal("pixels stored in tool result")
	}
	ctx := core.WithEvent(context.Background(), ev)
	result, err = s.SaveToolImage(ctx, "capture.png", []byte("PNG fixture"), true)
	if err != nil || !strings.Contains(result, `"sent":true`) {
		t.Fatal(result, err)
	}
}
