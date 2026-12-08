package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"gobot/core"
)

func TestReasoningEffortAndToolContinuation(t *testing.T) {
	for _, effort := range []string{"", "max"} {
		t.Run(effort, func(t *testing.T) {
			client := NewClient(&core.AIConfig{BaseURL: "http://model.invalid", Timeout: 3, ReasoningEffort: effort})
			if effort != "" {
				enabled := true
				client.cfg.ThinkingEnabled = &enabled
			}
			calls := 0
			client.http.Transport = modelTransportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if effort == "" {
					if _, ok := body["reasoning_effort"]; ok {
						t.Fatal("sent unconfigured reasoning")
					}
					if _, ok := body["thinking"]; ok {
						t.Fatal("sent unconfigured thinking")
					}
				} else if string(body["reasoning_effort"]) != `"max"` {
					t.Fatal("effort omitted")
				}
				if effort != "" && !strings.Contains(string(body["thinking"]), `"enabled"`) {
					t.Fatal("thinking not enabled")
				}
				if calls == 2 && !strings.Contains(string(body["messages"]), `"reasoning_content":"private reasoning"`) {
					t.Fatal("lost reasoning in tool continuation")
				}
				result := `{"choices":[{"message":{"role":"assistant","content":"public text","reasoning_content":"private reasoning","tool_calls":[{"id":"one","type":"function","function":{"name":"test","arguments":"{}"}}]}}]}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(result))}, nil
			})
			msg, err := client.Complete(context.Background(), nil, nil)
			if err != nil || msg.TextContent() != "public text" {
				t.Fatal(msg, err)
			}
			if estimateMessageListTokens([]Message{*msg}) <= estimateMessageListTokens([]Message{NewTextMessage("assistant", "public text")}) {
				t.Fatal("reasoning missing from token budget")
			}
			if _, err := client.Complete(context.Background(), []Message{*msg}, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
