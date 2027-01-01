package ai

import (
	"context"
	"strings"
	"testing"
)

// 现有行为锁定：遗留代码模式仍然静音群内插话与主动搭话。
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

// B18 重新定义后的语义：code 入口被拒绝，且“被拒绝”不会产生任何静音；
// 只有历史遗留的 Mode=code 会话继续静音。
func TestCodeEntryRefusedWithoutMutingGroup(t *testing.T) {
	s, q := interjectionFixture(t, true)

	ev := securityEvent("1", "10", "/mode code")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/mode code 应被处理")
	}
	reply := nextReply(t, s)
	if !strings.Contains(reply, "移交子代理") || !strings.Contains(reply, "spawn_subagent") {
		t.Fatalf("code 入口应给出迁移说明: %q", reply)
	}
	if !s.proactiveChatAllowed("10") {
		t.Fatal("被拒绝的 code 切换不得静音群内插话")
	}
	if !q.enabled("10") {
		t.Fatal("被拒绝的 code 切换不得关闭插话入口")
	}

	// 遗留会话仍按原行为静音，迁移期不能悄悄改变。
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	if s.proactiveChatAllowed("10") {
		t.Fatal("遗留 code 会话必须保持静音")
	}
	if !legacyQuietMode(ModeCode) || legacyQuietMode(ModeWork) {
		t.Fatal("静音判定依据必须只认遗留 code")
	}
}
