package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/mood"
)

func interjectionFixture(t *testing.T, manual bool) (*Service, *interjectionScheduler) {
	t.Helper()
	s := groupPolicyFixture(t)
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	<-s.bot.Sender.(*securitySender).sent
	s.cfg.Mood.Enabled, s.cfg.Mood.Proactive = true, true
	s.cfg.AI.MentionOnly = true
	st, err := mood.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.SetMoodManager(NewMoodManager(st, s.bot, 10))
	s.moodMgr.SetPunish(false, 30, time.Minute)
	s.moodMgr.SetLLM(func(context.Context, string) (EmotionResult, error) { return EmotionResult{}, nil })
	q := s.interjections
	if manual {
		q.once.Do(func() {})
	}
	return s, q
}

func readyInterjection(t *testing.T, q *interjectionScheduler) *interjectionJob {
	t.Helper()
	q.mu.Lock()
	q.groups["10"].due = time.Now().Add(-time.Second)
	q.mu.Unlock()
	job, _ := q.take(context.Background(), time.Now())
	if job == nil {
		t.Fatal("expected a pending interjection")
	}
	return job
}

func assertNoInterjectionSent(t *testing.T, s *Service) {
	t.Helper()
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		t.Fatalf("unexpected output: %s", msg)
	default:
	}
}

func TestInterjectionBatchesWithoutTakingConversationLock(t *testing.T) {
	s, q := interjectionFixture(t, true)
	s.cfg.AI.SessionMode = "merged"
	unlock, err := s.lockConversation(context.Background(), securityEvent("1", "10", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	handled := make(chan struct{})
	go func() {
		s.Handle(context.Background(), s.bot, securityEvent("3", "10", "最近在研究怎么种番茄"))
		s.Handle(context.Background(), s.bot, securityEvent("4", "10", "阳台日照不够该怎么办"))
		close(handled)
	}()
	awaitSignal(t, handled, "passive ingress waited for conversation lock")
	if job, _ := q.take(context.Background(), time.Now()); job != nil {
		t.Fatal("evaluated before quiet window")
	}
	var calls int
	q.draft = func(ctx context.Context, gid string) (interjectionDraft, error) {
		calls++
		text := s.recentGroupContext(gid, 15)[0].TextContent()
		if !strings.Contains(text, "种番茄") || !strings.Contains(text, "日照不够") {
			t.Errorf("batch lost recent messages: %s", text)
		}
		return interjectionDraft{Mode: "chat", Reply: "番茄需要充足日照，先记录一下阳台每天的直射光时长吧。"}, nil
	}
	q.run(readyInterjection(t, q))
	if calls != 1 {
		t.Fatalf("expected one decision/draft call, got %d", calls)
	}
	select {
	case <-s.bot.Sender.(*securitySender).sent:
	default:
		t.Fatal("no interjection sent")
	}
	if job, _ := q.take(context.Background(), time.Now().Add(2*time.Hour)); job != nil {
		t.Fatal("same batch evaluated again without new input")
	}
}

func TestInterjectionExplicitRequestCancelsBackground(t *testing.T) {
	s, q := interjectionFixture(t, false)
	s.cfg.AI.SessionMode = "merged"
	q.opts.quiet, q.opts.maxWait = time.Millisecond, 5*time.Millisecond
	started, canceled := make(chan struct{}), make(chan struct{})
	q.draft = func(ctx context.Context, _ string) (interjectionDraft, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		// Even a provider that returns a draft after cancellation cannot send it.
		return interjectionDraft{Mode: "chat", Reply: "不应发送的旧话题"}, nil
	}
	s.Handle(context.Background(), s.bot, securityEvent("3", "10", "阳台的番茄需要怎么养护"))
	awaitSignal(t, started, "automatic decision did not start")
	unlock, err := s.lockConversation(context.Background(), securityEvent("1", "10", ""))
	if err != nil {
		t.Fatal(err)
	}
	ev := securityEvent("1", "10", "帮忙回答一个新问题")
	// 适配层在消息明确 @ 机器人时设置该标记。
	ev.Mentioned = true
	done := make(chan struct{})
	go func() { s.Handle(context.Background(), s.bot, ev); close(done) }()
	awaitSignal(t, canceled, "explicit request failed to cancel background model")
	select {
	case <-done:
		t.Error("explicit request should still be waiting for the held conversation lock")
	default:
	}
	unlock()
	awaitSignal(t, done, "explicit request blocked on automatic model")
	for len(s.bot.Sender.(*securitySender).sent) > 0 {
		if strings.Contains(<-s.bot.Sender.(*securitySender).sent, "旧话题") {
			t.Fatal("stale interjection sent")
		}
	}
}

func TestInterjectionStaleDisableAndShutdown(t *testing.T) {
	for _, action := range []string{"new_message", "normal_reply", "disable", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			s, q := interjectionFixture(t, true)
			q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
			q.draft = func(ctx context.Context, _ string) (interjectionDraft, error) {
				switch action {
				case "new_message":
					q.observe(securityEvent("4", "10", "现在换个话题讨论自行车"), true)
				case "normal_reply":
					s.recordGroupMsg("10", "assistant", "", "已经回复了这个话题")
				case "disable":
					s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai off"))
					<-s.bot.Sender.(*securitySender).sent
				case "shutdown":
					q.mu.Lock()
					q.cancel()
					q.mu.Unlock()
				}
				if ctx.Err() == nil {
					t.Error("obsolete model request not canceled")
				}
				return interjectionDraft{Mode: "chat", Reply: "这个回复不应发送"}, nil
			}
			q.run(readyInterjection(t, q))
			assertNoInterjectionSent(t, s)
			if len(q.history["10"].Sent) != 0 {
				t.Fatal("stale/disabled draft consumed successful-send quota")
			}
		})
	}
}

func TestInterjectionWorkerStopsWithBot(t *testing.T) {
	s, q := interjectionFixture(t, false)
	q.opts.quiet = time.Millisecond
	started, done := make(chan struct{}), make(chan struct{})
	q.draft = func(ctx context.Context, _ string) (interjectionDraft, error) {
		close(started)
		<-ctx.Done()
		close(done)
		return interjectionDraft{}, ctx.Err()
	}
	s.Handle(context.Background(), s.bot, securityEvent("3", "10", "今天来讨论阳台植物养护"))
	awaitSignal(t, started, "worker did not start")
	s.bot.Shutdown()
	awaitSignal(t, done, "shutdown failed to cancel automatic model")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.bot.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoInterjectionSent(t, s)
}

func TestInterjectionCooldownQuotaDuplicateAndPersistence(t *testing.T) {
	s, q := interjectionFixture(t, true)
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.draft = func(context.Context, string) (interjectionDraft, error) {
		return interjectionDraft{Mode: "chat", Reply: "番茄需要足够的直射阳光。"}, nil
	}
	q.run(readyInterjection(t, q))
	<-s.bot.Sender.(*securitySender).sent
	h := q.history["10"]
	if !h.NextChat.After(time.Now()) || !h.NextCare.After(time.Now()) || len(h.Sent) != 1 {
		t.Fatalf("missing successful-send cooldown/quota: %+v", h)
	}
	restored := newInterjectionScheduler(s, q.store)
	if !restored.history["10"].NextChat.Equal(h.NextChat) || len(restored.history["10"].Sent) != 1 || restored.history["10"].LastReply != h.LastReply {
		t.Fatal("restart lost cooldown/quota/duplicate protection")
	}
	q.observe(securityEvent("4", "10", "来讨论一下阳台日照时间"), true)
	if job, _ := q.take(context.Background(), time.Now()); job != nil {
		t.Fatal("ignored cooldown")
	}
	q.mu.Lock()
	q.groups["10"].suppressUntil, q.groups["10"].nextEval = time.Time{}, time.Time{}
	h.NextChat, h.NextCare = time.Time{}, time.Time{}
	q.history["10"] = h
	q.mu.Unlock()
	q.run(readyInterjection(t, q))
	assertNoInterjectionSent(t, s) // Same normalized reply, even after cooldown.
	q.observe(securityEvent("4", "10", "这次讨论不同品种怎么选"), true)
	q.mu.Lock()
	q.groups["10"].nextEval = time.Time{}
	h = q.history["10"]
	h.Sent = make([]time.Time, q.opts.hourlyLimit)
	for i := range h.Sent {
		h.Sent[i] = time.Now().Add(-30 * time.Minute)
	}
	q.history["10"] = h
	q.mu.Unlock()
	if job, _ := q.take(context.Background(), time.Now()); job != nil {
		t.Fatal("ignored rolling hourly limit")
	}
}

func TestInterjectionFailureBackoffDoesNotUseSendQuota(t *testing.T) {
	_, q := interjectionFixture(t, true)
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.draft = func(context.Context, string) (interjectionDraft, error) {
		return interjectionDraft{}, errors.New("provider unavailable")
	}
	q.run(readyInterjection(t, q))
	if h := q.history["10"]; len(h.Sent) > 0 || !h.NextChat.IsZero() {
		t.Fatal("failed decision consumed successful-send cooldown")
	}
	if !q.globalNext.After(time.Now()) || !q.groups["10"].nextEval.After(time.Now()) {
		t.Fatal("provider failure did not back off")
	}
	q.observe(securityEvent("3", "10", "新的消息也不能绕过退避"), true)
	if job, _ := q.take(context.Background(), time.Now()); job != nil {
		t.Fatal("new input bypassed provider backoff")
	}
	q.backoff("10")
	if time.Until(q.globalNext) < 110*time.Second {
		t.Fatal("repeated failure did not increase backoff")
	}
}

func TestInterjectionCandidateAndDisabledGroup(t *testing.T) {
	s, q := interjectionFixture(t, true)
	for _, text := range []string{"", "🙂🙂🙂", "哈哈哈哈哈哈哈", "/help", "好的", "[CQ:image,file=x]"} {
		q.observe(securityEvent("3", "10", text), true)
		if q.groups["10"].pending {
			t.Errorf("noise scheduled: %q", text)
		}
	}
	ev := securityEvent("3", "10", "这条消息是明确给别人说的")
	ev.Message = append(ev.Message, core.Segment{Type: "at", Data: map[string]interface{}{"qq": "4"}})
	q.observe(ev, true)
	if q.groups["10"].pending {
		t.Fatal("message directed at another person scheduled")
	}
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai off"))
	q.observe(securityEvent("3", "10", "关闭后的消息不能自动插话"), true)
	if q.groups["10"].pending {
		t.Fatal("disabled group scheduled")
	}
}

func TestInterjectionWakesMainAgentWithAllRecentMessages(t *testing.T) {
	s, q := interjectionFixture(t, true)
	s.cfg.AI.SessionMode = "merged"
	s.cfg.AI.MaxHistory = 200
	var gotMessages []Message
	var gotTools []Tool
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Messages []Message `json:"messages"`
			Tools    []Tool    `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		gotMessages, gotTools = req.Messages, req.Tools
		completeText(w, "番茄喜欢充足的阳光。")
	})
	// 超过旧实现的 15 条上限，验证最近所有用户消息都追加进主 agent 上下文。
	for i := 0; i < 20; i++ {
		s.recordGroupMsg("10", "user", "3", fmt.Sprintf("群聊历史消息第%02d条，关于阳台植物养护", i))
	}
	s.recordGroupMsg("10", "user", "4", "最新一条：番茄叶子发黄怎么办")
	q.observe(securityEvent("4", "10", "最新一条：番茄叶子发黄怎么办"), true)
	q.run(readyInterjection(t, q))
	if calls.Load() != 1 {
		t.Fatalf("expected one main agent model call, got %d", calls.Load())
	}
	joined := joinedMessages(gotMessages)
	for i := 0; i < 20; i++ {
		want := fmt.Sprintf("群聊历史消息第%02d条", i)
		if !strings.Contains(joined, want) {
			t.Fatalf("main agent context missing %q", want)
		}
	}
	if !strings.Contains(joined, "最新一条：番茄叶子发黄怎么办") || !strings.Contains(joined, "[自动插话唤醒]") {
		t.Fatalf("main agent context missing latest/wake text: %s", joined)
	}
	if len(gotMessages) == 0 || !strings.Contains(gotMessages[0].TextContent(), "你的身份") {
		t.Fatalf("未使用主 agent system prompt: %+v", gotMessages)
	}
	// 核心理念：AI 主动权最大，主 agent 唤醒轮保留全部发言工具。
	seenTools := map[string]bool{}
	for _, tool := range gotTools {
		seenTools[tool.Function.Name] = true
	}
	for _, want := range []string{"qq_send_message", "send_multiple_messages", "send_group_message", "qq_call_api"} {
		if !seenTools[want] {
			t.Errorf("interjection turn missing speech tool %s", want)
		}
	}
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		if !strings.Contains(msg, "番茄喜欢充足的阳光") {
			t.Fatalf("unexpected interjection reply: %q", msg)
		}
	default:
		t.Fatal("no interjection sent")
	}
	sessions, err := s.session.List("group", "10", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("merged session missing: %+v %v", sessions, err)
	}
	stored, err := s.session.Get(sessions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var userMsgs, assistantMsgs []string
	for _, m := range stored.Messages {
		if m.Role == "user" {
			userMsgs = append(userMsgs, m.Content)
		} else if strings.TrimSpace(m.Content) != "" {
			assistantMsgs = append(assistantMsgs, m.Content)
		}
	}
	if len(userMsgs) != 22 {
		t.Fatalf("expected 21 recent messages + 1 wake message, got %d: %+v", len(userMsgs), userMsgs)
	}
	if !strings.Contains(userMsgs[0], "群聊历史消息第00条") || !strings.Contains(userMsgs[len(userMsgs)-1], "[自动插话唤醒]") {
		t.Fatalf("recent messages/wake order wrong: first=%q last=%q", userMsgs[0], userMsgs[len(userMsgs)-1])
	}
	if len(assistantMsgs) == 0 || !strings.Contains(assistantMsgs[len(assistantMsgs)-1], "番茄喜欢充足的阳光") {
		t.Fatalf("assistant reply not retained in session: %+v", assistantMsgs)
	}
}

func TestInterjectionSilentKeepsContextWithoutSending(t *testing.T) {
	s, q := interjectionFixture(t, true)
	s.cfg.AI.SessionMode = "merged"
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		completeText(w, "[SILENT]")
	})
	s.recordGroupMsg("10", "user", "3", "最近在研究阳台上种番茄")
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.run(readyInterjection(t, q))
	if calls.Load() != 1 {
		t.Fatalf("expected one model call, got %d", calls.Load())
	}
	assertNoInterjectionSent(t, s)
	sessions, err := s.session.List("group", "10", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("merged session missing: %+v %v", sessions, err)
	}
	stored, err := s.session.Get(sessions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var userMsgs []string
	for _, m := range stored.Messages {
		if m.Role == "user" {
			userMsgs = append(userMsgs, m.Content)
		}
		if m.Role == "assistant" && strings.Contains(m.Content, "[SILENT]") {
			t.Fatalf("silent marker leaked into session: %+v", stored.Messages)
		}
	}
	if len(userMsgs) != 2 || !strings.Contains(userMsgs[0], "种番茄") || !strings.Contains(userMsgs[1], "[自动插话唤醒]") {
		t.Fatalf("silent wake context wrong: %+v", userMsgs)
	}
}

func TestInterjectionMainAgentCanSpeakWithTools(t *testing.T) {
	s, q := interjectionFixture(t, true)
	s.cfg.AI.SessionMode = "merged"
	s.cfg.AI.MaxHistory = 200
	var calls atomic.Int32
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{"message": map[string]interface{}{
				"role": "assistant", "tool_calls": []ToolCall{callFor("qq_send_message", `{"message":"工具直接发出的插话"}`, "send-1")},
			}}}})
			return
		}
		completeText(w, "[SILENT]")
	})
	s.recordGroupMsg("10", "user", "3", "最近在研究阳台上种番茄")
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.run(readyInterjection(t, q))
	if calls.Load() != 2 {
		t.Fatalf("expected tool call + follow-up, got %d model calls", calls.Load())
	}
	select {
	case msg := <-s.bot.Sender.(*securitySender).sent:
		if !strings.Contains(msg, "工具直接发出的插话") {
			t.Fatalf("unexpected tool message: %q", msg)
		}
	default:
		t.Fatal("speech tool message not sent")
	}
	assertNoInterjectionSent(t, s)
	if h := q.history["10"]; !h.NextChat.After(time.Now()) || len(h.Sent) != 1 {
		t.Fatalf("speech via tool did not record wake cooldown: %+v", h)
	}
}

func TestInterjectionDoesNotAppendSameMessagesTwice(t *testing.T) {
	s, q := interjectionFixture(t, true)
	s.cfg.AI.SessionMode = "merged"
	s.cfg.AI.MaxHistory = 200
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		completeText(w, "番茄需要充足的阳光。")
	})
	s.recordGroupMsg("10", "user", "3", "第一次讨论阳台番茄")
	q.observe(securityEvent("3", "10", "第一次讨论阳台番茄"), true)
	q.run(readyInterjection(t, q))
	<-s.bot.Sender.(*securitySender).sent
	// 清掉冷却/配额/暂停，模拟下一批新消息再次触发。
	q.mu.Lock()
	q.groups["10"].suppressUntil, q.groups["10"].nextEval = time.Time{}, time.Time{}
	h := q.history["10"]
	h.NextChat, h.NextCare = time.Time{}, time.Time{}
	q.history["10"] = h
	q.mu.Unlock()
	s.recordGroupMsg("10", "user", "4", "第二次讨论番茄浇水")
	q.observe(securityEvent("4", "10", "第二次讨论番茄浇水"), true)
	q.run(readyInterjection(t, q))
	sessions, err := s.session.List("group", "10", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("merged session missing: %+v %v", sessions, err)
	}
	stored, err := s.session.Get(sessions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var joined strings.Builder
	for _, m := range stored.Messages {
		joined.WriteString(m.Content)
		joined.WriteString("\n")
	}
	if n := strings.Count(joined.String(), "第一次讨论阳台番茄"); n != 1 {
		t.Fatalf("old recent message appended %d times: %s", n, joined.String())
	}
	if n := strings.Count(joined.String(), "第二次讨论番茄浇水"); n != 1 {
		t.Fatalf("new recent message appended %d times: %s", n, joined.String())
	}
}

func TestIsInterjectionSilent(t *testing.T) {
	for _, text := range []string{"", "  ", "[SILENT]", "SILENT", "【SILENT】", "`[SILENT]`"} {
		if !isInterjectionSilent(text) {
			t.Errorf("should be silent: %q", text)
		}
	}
	for _, text := range []string{"好的", "[SILENT] 但是我想说", "番茄"} {
		if isInterjectionSilent(text) {
			t.Errorf("should not be silent: %q", text)
		}
	}
}

type interjectionFailSender struct{ *securitySender }

func (s *interjectionFailSender) SendMessageWithReceipt(context.Context, string, string, []core.Segment) (string, error) {
	return "", errors.New("uncertain send")
}

func TestInterjectionSendFailureDoesNotReserveLongCooldownOrRetry(t *testing.T) {
	s, q := interjectionFixture(t, true)
	base := s.bot.Sender.(*securitySender)
	s.bot.SetSender(&interjectionFailSender{base})
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.draft = func(context.Context, string) (interjectionDraft, error) {
		return interjectionDraft{Mode: "care", Reply: "愿意说说今天发生了什么吗？"}, nil
	}
	q.run(readyInterjection(t, q))
	h := q.history["10"]
	if !h.NextChat.IsZero() || !h.NextCare.IsZero() || len(h.Sent) > 0 {
		t.Fatal("send failure reserved successful-send cooldown or quota")
	}
	if job, _ := q.take(context.Background(), time.Now().Add(time.Hour)); job != nil {
		t.Fatal("uncertain send automatically retried")
	}
	select {
	case <-base.sent:
		t.Fatal("unexpected fallback send")
	default:
	}
}

func TestInterjectionRespectsSessionMode(t *testing.T) {
	for _, mode := range []string{"merged", "separate"} {
		t.Run(mode, func(t *testing.T) {
			s, q := interjectionFixture(t, true)
			s.cfg.AI.SessionMode = mode
			q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
			q.draft = func(context.Context, string) (interjectionDraft, error) {
				return interjectionDraft{Mode: "chat", Reply: "番茄需要充足的阳光。"}, nil
			}
			q.run(readyInterjection(t, q))
			sessions, err := s.session.List("group", "10", "")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "separate" {
				if len(sessions) != 0 {
					t.Fatal("automatic chatter invented a user=0 session")
				}
				assertNoInterjectionSent(t, s)
			}
			if mode == "merged" {
				if len(sessions) != 1 {
					t.Fatal("merged session missing")
				}
				stored, err := s.session.Get(sessions[0].ID)
				if err != nil || len(stored.Messages) != 1 || stored.Messages[0].Role != "assistant" {
					t.Fatal("merged session did not retain the interjection")
				}
			}
		})
	}
}

func TestInterjectionDropsOldPendingMessagesAndBoundsBatches(t *testing.T) {
	_, q := interjectionFixture(t, true)
	q.observe(securityEvent("3", "10", "最近在研究阳台上种番茄"), true)
	q.mu.Lock()
	first := time.Now().Add(-q.opts.maxWait)
	q.groups["10"].first = first
	q.mu.Unlock()
	q.observe(securityEvent("4", "10", "群里持续在讨论其他植物"), true)
	if q.groups["10"].due.After(first.Add(q.opts.maxWait)) {
		t.Fatal("continuous messages postponed evaluation beyond max wait")
	}
	q.mu.Lock()
	q.groups["10"].latest = time.Now().Add(-3 * time.Minute)
	q.mu.Unlock()
	if job, _ := q.take(context.Background(), time.Now()); job != nil || q.groups["10"].pending {
		t.Fatal("old pending batch was not discarded")
	}
}
