package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"gobot/store/perm"
)

func autoTriggerFixture(t *testing.T, reply string, status int, capture *[]Message) *Service {
	t.Helper()
	s := securityFixture(t)
	if err := s.perm.SetGroupBot("10", true); err != nil {
		t.Fatal(err)
	}
	on, off, one := true, false, 1.0
	if err := s.perm.ConfigureGroupAI("10", "1", "1", perm.GroupAIPatch{Enabled: &on, MentionOnly: &off, ReplyProbability: &one}); err != nil {
		t.Fatal(err)
	}
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if capture != nil {
			*capture = req.Messages
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"bad request"}`))
			return
		}
		completeText(w, reply)
	})
	return s
}

func TestGroupAutoTriggerSilentReplyIsDropped(t *testing.T) {
	var captured []Message
	s := autoTriggerFixture(t, "[SILENT]", 0, &captured)
	ev := securityEvent("3", "10", "🤔")
	s.Handle(context.Background(), s.bot, ev)
	joined := joinedMessages(captured)
	if !strings.Contains(joined, "系统按概率给你的旁听机会") || !strings.Contains(joined, "[SILENT]") {
		t.Fatalf("auto trigger note missing from request: %s", joined)
	}
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		t.Fatalf("silent auto reply was sent: %q", msg)
	default:
	}
	sessions, err := s.session.List("group", "10", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("session missing: %+v %v", sessions, err)
	}
	stored, err := s.session.Get(sessions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range stored.Messages {
		if m.Role == "assistant" && strings.Contains(m.Content, "[SILENT]") {
			t.Fatalf("silent marker leaked into session: %+v", stored.Messages)
		}
	}
}

func TestGroupAutoTriggerNormalReplyIsDelivered(t *testing.T) {
	var captured []Message
	s := autoTriggerFixture(t, "这表情包够凶，主人这是打算用眼神解决冲突？", 0, &captured)
	ev := securityEvent("3", "10", "🤔")
	s.Handle(context.Background(), s.bot, ev)
	if !strings.Contains(joinedMessages(captured), "系统按概率给你的旁听机会") {
		t.Fatal("auto trigger note missing")
	}
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		if !strings.Contains(msg, "这表情包够凶") {
			t.Fatalf("unexpected reply: %q", msg)
		}
	default:
		t.Fatal("normal auto-triggered reply was not delivered")
	}
}

func TestGroupDirectMentionSkipsAutoTriggerNote(t *testing.T) {
	var captured []Message
	s := autoTriggerFixture(t, "在的", 0, &captured)
	ev := securityEvent("3", "10", "在吗")
	ev.Mentioned = true
	s.Handle(context.Background(), s.bot, ev)
	if strings.Contains(joinedMessages(captured), "系统按概率给你的旁听机会") {
		t.Fatal("direct mention should not carry auto-trigger note")
	}
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		if !strings.Contains(msg, "在的") {
			t.Fatalf("unexpected reply: %q", msg)
		}
	default:
		t.Fatal("direct mention reply was not delivered")
	}
}

func TestGroupAutoTriggerFailureStaysSilent(t *testing.T) {
	s := autoTriggerFixture(t, "", http.StatusBadRequest, nil)
	ev := securityEvent("3", "10", "🤔")
	s.Handle(context.Background(), s.bot, ev)
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		t.Fatalf("auto trigger failure spammed group: %q", msg)
	default:
	}
}
