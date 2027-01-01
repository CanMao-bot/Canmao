package ai

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

type typingCall struct {
	userID  string
	seconds int
}

type typingTestSender struct {
	*securitySender
	mu     sync.Mutex
	calls  []typingCall
	notify chan typingCall
	err    error
}

func (s *typingTestSender) NotifyTyping(_ context.Context, userID string, seconds int) error {
	call := typingCall{userID: userID, seconds: seconds}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.mu.Unlock()
	select {
	case s.notify <- call:
	default:
	}
	return s.err
}

func (s *typingTestSender) callsCopy() []typingCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]typingCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func typingStub(t *testing.T, s *Service) *typingTestSender {
	t.Helper()
	stub := &typingTestSender{
		securitySender: s.bot.Sender.(*securitySender),
		notify:         make(chan typingCall, 8),
	}
	s.bot.SetSender(stub)
	return stub
}

func waitTypingCall(t *testing.T, stub *typingTestSender) typingCall {
	t.Helper()
	select {
	case call := <-stub.notify:
		return call
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for typing indicator")
	}
	return typingCall{}
}

func TestTypingIndicatorSentForPrivateTurn(t *testing.T) {
	s := securityFixture(t)
	stub := typingStub(t, s)
	ctx, stop := s.startTypingIndicator(context.Background(), securityEvent("1", "", "帮我看下"))
	if stop == nil {
		t.Fatal("私聊回合应启动输入状态")
	}
	call := waitTypingCall(t, stub)
	if call.userID != "1" || call.seconds != typingDurationSeconds {
		t.Fatalf("typing call = %+v", call)
	}
	stop()
	if got := len(stub.callsCopy()); got != 1 {
		t.Fatalf("单次回合不应重复刷新输入状态: %d", got)
	}
	_ = ctx
}

func TestTypingIndicatorRefreshesAfterIntermediateMessage(t *testing.T) {
	s := securityFixture(t)
	stub := typingStub(t, s)
	ctx, stop := s.startTypingIndicator(context.Background(), securityEvent("1", "", "帮我查一下"))
	if stop == nil {
		t.Fatal("私聊回合应启动输入状态")
	}
	waitTypingCall(t, stub)
	pingTyping(ctx)
	waitTypingCall(t, stub)
	stop()
}

func TestTypingIndicatorSkippedForGroupAndSystemTurns(t *testing.T) {
	s := securityFixture(t)
	stub := typingStub(t, s)
	if _, stop := s.startTypingIndicator(context.Background(), securityEvent("1", "10", "群消息")); stop != nil {
		t.Fatal("群聊不支持输入状态，不应启动")
	}
	hookCtx := context.WithValue(context.Background(), hookTurnKey{}, true)
	if _, stop := s.startTypingIndicator(hookCtx, securityEvent("1", "", "钩子")); stop != nil {
		t.Fatal("钩子轮次不应展示输入状态")
	}
	interCtx := context.WithValue(context.Background(), interjectionTurnKey{}, true)
	if _, stop := s.startTypingIndicator(interCtx, securityEvent("1", "", "插话")); stop != nil {
		t.Fatal("自动插话轮次不应展示输入状态")
	}
	if got := len(stub.callsCopy()); got != 0 {
		t.Fatalf("不应发送输入状态: %d", got)
	}
}

func TestPrivateTurnShowsTypingIndicatorBeforeReply(t *testing.T) {
	s := securityFixture(t)
	stub := typingStub(t, s)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		completeText(w, "在的")
	})
	if !s.Handle(context.Background(), s.bot, securityEvent("1", "", "在吗")) {
		t.Fatal("私聊事件未被处理")
	}
	calls := stub.callsCopy()
	if len(calls) == 0 || calls[0].userID != "1" || calls[0].seconds != typingDurationSeconds {
		t.Fatalf("私聊任务未展示输入状态: %+v", calls)
	}
	select {
	case msg := <-stub.sent:
		if msg != "在的" {
			t.Fatalf("reply = %q", msg)
		}
	default:
		t.Fatal("回复未发送")
	}
}
