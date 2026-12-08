package ai

import (
	"testing"
)

func TestCodeModeMutesInterjection(t *testing.T) {
	s, q := interjectionFixture(t, true)
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	if s.proactiveChatAllowed("10") {
		t.Fatal("代码模式不应允许主动搭话")
	}
	if q.enabled("10") {
		t.Fatal("代码模式应关闭插话入口")
	}
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.mu.Lock()
	pending := q.groups["10"].pending
	q.mu.Unlock()
	if pending {
		t.Fatal("代码模式不应排入插话候选")
	}
}