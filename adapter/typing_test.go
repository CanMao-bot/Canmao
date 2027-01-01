package adapter

import (
	"context"
	"net/http"
	"testing"
)

func TestNotifyTypingSendsProactiveC2CInputNotify(t *testing.T) {
	bot, platform := newTestBot(t)
	if err := bot.NotifyTyping(context.Background(), "USER_A", 60); err != nil {
		t.Fatal(err)
	}
	req := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == http.MethodPost && r.Path == "/v2/users/USER_A/messages"
	})
	if req.Path == "" {
		t.Fatal("单聊输入状态请求缺失")
	}
	if intValue(req.Body["msg_type"]) != 6 {
		t.Fatalf("msg_type = %v, want 6", req.Body["msg_type"])
	}
	notify, ok := req.Body["input_notify"].(map[string]interface{})
	if !ok || intValue(notify["input_type"]) != 1 || intValue(notify["input_second"]) != 60 {
		t.Fatalf("input_notify = %#v", req.Body["input_notify"])
	}
	if _, has := req.Body["msg_id"]; has {
		t.Fatal("输入状态不应携带 msg_id（避免占用被动回复额度）")
	}
	if _, has := req.Body["msg_seq"]; has {
		t.Fatal("输入状态不应携带 msg_seq")
	}
	if rows := bot.RecentMessages("u:USER_A", 10, 0); len(rows) != 0 {
		t.Fatalf("输入状态不应进入消息历史: %+v", rows)
	}
}

func TestNotifyTypingClampsDurationAndRejectsEmptyUser(t *testing.T) {
	bot, platform := newTestBot(t)
	if err := bot.NotifyTyping(context.Background(), "USER_A", 120); err != nil {
		t.Fatal(err)
	}
	req := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == http.MethodPost && r.Path == "/v2/users/USER_A/messages"
	})
	notify, _ := req.Body["input_notify"].(map[string]interface{})
	if intValue(notify["input_second"]) != 60 {
		t.Fatalf("input_second = %v, want 60", notify["input_second"])
	}
	if err := bot.NotifyTyping(context.Background(), "  ", 60); err == nil {
		t.Fatal("空 userID 应被拒绝")
	}
}
