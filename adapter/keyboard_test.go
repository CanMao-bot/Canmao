package adapter

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// sendWithKeyboard 通过 qq_call_api 的 send_group_message 发一条带按钮的消息,
// 返回平台实际收到的 JSON 请求体。
func sendWithKeyboard(t *testing.T, keyboard interface{}) (map[string]interface{}, error) {
	t.Helper()
	bot, platform := newTestBot(t)
	_, err := bot.CallQQAPI(context.Background(), "send_group_message", map[string]interface{}{
		"group_id": "G10", "content": "请选择", "keyboard": keyboard,
	})
	req := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/messages")
	})
	return req.Body, err
}

func legacyKeyboard() map[string]interface{} {
	return map[string]interface{}{
		"content": map[string]interface{}{
			"rows": []interface{}{
				map[string]interface{}{"buttons": []interface{}{
					map[string]interface{}{
						"id":          "btn-ok",
						"render_data": map[string]interface{}{"label": "确认", "visited_label": "已确认", "style": float64(1)},
						"action": map[string]interface{}{
							"type": float64(2), "permission": map[string]interface{}{"type": float64(2)}, "data": "ok",
						},
					},
				}},
			},
		},
	}
}

func canonicalKeyboard() map[string]interface{} {
	return map[string]interface{}{
		"content": map[string]interface{}{
			"row_btns": []interface{}{
				map[string]interface{}{"btns": []interface{}{
					map[string]interface{}{"id": "btn-ok", "render_data": map[string]interface{}{"label": "确认"}},
				}},
			},
		},
	}
}

// TestKeyboardPayloadUsesMeasuredStructure 断言发给平台的 JSON 键名是
// content.row_btns[].btns[]; 旧写法 content.rows[].buttons[] 实测被拒
// (40011000 请求数据异常), 因此调用方即使传旧键名也不许原样转发。
func TestKeyboardPayloadUsesMeasuredStructure(t *testing.T) {
	body, err := sendWithKeyboard(t, legacyKeyboard())
	if err != nil {
		t.Fatal(err)
	}
	keyboard, ok := body["keyboard"].(map[string]interface{})
	if !ok {
		t.Fatalf("keyboard missing from serialized payload: %v", body)
	}
	content, ok := keyboard["content"].(map[string]interface{})
	if !ok {
		t.Fatalf("keyboard.content missing: %v", keyboard)
	}
	if _, exists := content["rows"]; exists {
		t.Fatalf("legacy rows key was forwarded: %v", content)
	}
	rows, ok := content["row_btns"].([]interface{})
	if !ok || len(rows) != 1 {
		t.Fatalf("row_btns missing or wrong length: %v", content["row_btns"])
	}
	row, ok := rows[0].(map[string]interface{})
	if !ok {
		t.Fatalf("row is not an object: %v", rows[0])
	}
	if _, exists := row["buttons"]; exists {
		t.Fatalf("legacy buttons key was forwarded: %v", row)
	}
	btns, ok := row["btns"].([]interface{})
	if !ok || len(btns) != 1 {
		t.Fatalf("btns missing or wrong length: %v", row["btns"])
	}
	button, ok := btns[0].(map[string]interface{})
	if !ok || button["id"] != "btn-ok" || button["action"].(map[string]interface{})["data"] != "ok" {
		t.Fatalf("button content lost during normalization: %v", btns[0])
	}
	// 键盘消息仍按文本消息发送, 不能被改写成 markdown 或富媒体。
	if body["msg_type"] != float64(0) || body["content"] != "请选择" {
		t.Fatalf("keyboard changed the message type: %v", body)
	}
}

// TestCanonicalKeyboardPassesThrough: 已经是实测结构的调用方不会被改写丢失字段。
func TestCanonicalKeyboardPassesThrough(t *testing.T) {
	body, err := sendWithKeyboard(t, canonicalKeyboard())
	if err != nil {
		t.Fatal(err)
	}
	content := body["keyboard"].(map[string]interface{})["content"].(map[string]interface{})
	rows := content["row_btns"].([]interface{})
	row := rows[0].(map[string]interface{})
	if _, exists := content["rows"]; exists {
		t.Fatalf("canonical keyboard gained a rows key: %v", content)
	}
	if _, exists := row["buttons"]; exists {
		t.Fatalf("canonical keyboard gained a buttons key: %v", row)
	}
	button := row["btns"].([]interface{})[0].(map[string]interface{})
	if button["id"] != "btn-ok" {
		t.Fatalf("canonical button lost: %v", button)
	}
}

// TestKeyboardPayloadRejectsMalformedStructure: 结构不完整时在本地报错,
// 不把注定被平台拒绝的请求发出去。
func TestKeyboardPayloadRejectsMalformedStructure(t *testing.T) {
	keyboardContent := func(row interface{}) map[string]interface{} {
		return map[string]interface{}{"content": map[string]interface{}{"row_btns": []interface{}{row}}}
	}
	emptyRow := map[string]interface{}{"btns": []interface{}{}}
	badButtons := map[string]interface{}{"buttons": "btn"}
	cases := []struct {
		name     string
		keyboard interface{}
	}{
		{"not-an-object", "rows=1"},
		{"no-rows", map[string]interface{}{"content": map[string]interface{}{}}},
		{"empty-rows", map[string]interface{}{"content": map[string]interface{}{"row_btns": []interface{}{}}}},
		{"row-not-object", keyboardContent("x")},
		{"empty-btns", keyboardContent(emptyRow)},
		{"btns-not-array", keyboardContent(badButtons)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := sendWithKeyboard(t, tc.keyboard)
			if err == nil {
				t.Fatalf("malformed keyboard accepted: %v", body)
			}
			if len(body) != 0 {
				t.Fatalf("malformed keyboard still reached the platform: %v", body)
			}
		})
	}
}
