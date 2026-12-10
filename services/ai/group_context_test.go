package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/session"
)

func seedRecent(s *Service, groupID string, msgs ...recentMsg) {
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	if s.recentMsgs == nil {
		s.recentMsgs = map[string][]recentMsg{}
	}
	s.recentMsgs[groupID] = append(s.recentMsgs[groupID], msgs...)
}

func seededSession(t *testing.T, s *Service, groupID string) *session.Session {
	t.Helper()
	ses, err := s.session.GetCurrent("group", groupID, "", "seed")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.Append(ses.ID, []session.Message{
		{Role: "user", Content: "HISTORY-USER-一 上一个话题"},
		{Role: "assistant", Content: "HISTORY-BOT-一 上一个回答"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	return ses
}

// B16 ③ 的核心回归: 群聊背景必须追加在历史之后。
// 注入前后，从 system prompt 到历史结束必须逐字节相同；否则 B15 查明的
// "动态段砍掉历史缓存"会原样复发。
func TestGroupContextInjectedAfterHistoryByteIdenticalPrefix(t *testing.T) {
	svc, _ := prefixFixture(t)
	ses := &session.Session{Mode: ModeWork, GroupID: "G1", Messages: []session.Message{
		{Role: "user", Content: "BYTE-HISTORY-USER 旧问题"},
		{Role: "assistant", Content: "BYTE-HISTORY-BOT 旧回答"},
	}}
	seedRecent(svc, "G1",
		recentMsg{role: "user", sender: "2", name: "阿强", content: "BYTE-BACKGROUND 流浪地球2 的太空电梯挺好看", at: svc.currentTime().Add(-2 * time.Minute)},
		recentMsg{role: "assistant", content: "BYTE-BOT 我也觉得", at: svc.currentTime().Add(-time.Minute)},
	)
	user := NewTextMessage("user", "BYTE-QUESTION 你怎么看")

	base := svc.buildReplyMessages(ses, "", nil, nil, user)
	note := svc.replyGroupContext("G1", "BYTE-QUESTION 你怎么看")
	if note == nil {
		t.Fatal("有群聊背景时应生成注记")
	}
	with := svc.buildReplyMessages(ses, "", nil, note, user)

	if len(with) != len(base)+1 {
		t.Fatalf("注入块应只多一条消息, base=%d with=%d", len(base), len(with))
	}
	// base 的最后一条是用户问题；它之前的一切必须逐字节不变。
	for i := 0; i < len(base)-1; i++ {
		if base[i].Role != with[i].Role || base[i].TextContent() != with[i].TextContent() {
			t.Fatalf("注入改变了历史之前的第 %d 条消息:\nbase=%q\nwith=%q", i, base[i].TextContent(), with[i].TextContent())
		}
	}
	if with[len(with)-1].Role != "user" || !strings.Contains(with[len(with)-1].TextContent(), "BYTE-QUESTION") {
		t.Fatal("最后一条必须仍是本轮用户问题")
	}
	injected := with[len(base)-1]
	if injected.Role != "system" || !strings.Contains(injected.TextContent(), "[群聊最近消息·背景参考") {
		t.Fatalf("注入块位置/角色不对: role=%s %q", injected.Role, injected.TextContent())
	}
	if !strings.Contains(injected.TextContent(), "BYTE-BACKGROUND") || !strings.Contains(injected.TextContent(), "阿强") {
		t.Fatalf("注入块丢了背景或发言人: %q", injected.TextContent())
	}
	// 历史本身必须排在注入块之前。
	histAt, bgAt := -1, -1
	for i, m := range with {
		if strings.Contains(m.TextContent(), "BYTE-HISTORY-BOT") {
			histAt = i
		}
		if strings.Contains(m.TextContent(), "BYTE-BACKGROUND") {
			bgAt = i
		}
	}
	if histAt < 0 || bgAt < 0 || histAt >= bgAt {
		t.Fatalf("背景块不在历史之后: history=%d background=%d", histAt, bgAt)
	}
	if len(ses.Messages) != 2 {
		t.Fatalf("渲染改动了会话存储: %d 条", len(ses.Messages))
	}
	for _, m := range ses.Messages {
		if strings.Contains(m.Content, "BYTE-BACKGROUND") || strings.Contains(m.Content, "群聊最近消息") {
			t.Fatal("注入块被写进了 session(B7/B9 会受影响)")
		}
	}
}

// N 与时间窗可配置: 超出时间窗的旧消息和超出条数的更早消息都不进注记；
// 当前这条 @ 消息不重复注入；发言人带昵称与主人标识。
func TestReplyGroupContextWindowLimitAndSpeakerLabels(t *testing.T) {
	svc, _ := prefixFixture(t)
	svc.cfg.AI.GroupContextLimit = 3
	svc.cfg.AI.GroupContextWindowMinutes = 30
	now := svc.currentTime()
	seedRecent(svc, "G1",
		recentMsg{role: "user", sender: "2", name: "阿强", content: "WINDOW-31MIN", at: now.Add(-31 * time.Minute)},
		recentMsg{role: "user", sender: "2", name: "阿强", content: "WINDOW-A", at: now.Add(-3 * time.Minute)},
		recentMsg{role: "user", sender: "1", name: "主人甲", content: "WINDOW-B", at: now.Add(-2 * time.Minute)},
		recentMsg{role: "assistant", content: "WINDOW-C", at: now.Add(-time.Minute)},
		recentMsg{role: "user", sender: "3", name: "旁观者", content: "WINDOW-D", at: now.Add(-time.Second)},
		recentMsg{role: "user", sender: "3", name: "旁观者", content: "WINDOW-CURRENT", at: now},
	)
	note := svc.replyGroupContext("G1", "WINDOW-CURRENT")
	text := note.TextContent()
	for _, want := range []string{"WINDOW-B", "WINDOW-C", "WINDOW-D", "主人甲（主人）", "你(机器人)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("注记缺少 %q:\n%s", want, text)
		}
	}
	for _, deny := range []string{"WINDOW-31MIN", "WINDOW-A", "WINDOW-CURRENT"} {
		if strings.Contains(text, deny) {
			t.Fatalf("注记不该包含 %q:\n%s", deny, text)
		}
	}
}

// 没有任何可用群消息时，也要给模型一条"程序事实: 你看不到"的注记，
// 而不是让它以为历史里应该有、于是拿旧会话顶上。
func TestReplyGroupContextAbsenceNote(t *testing.T) {
	svc, _ := prefixFixture(t)
	svc.cfg.AI.GroupContextWindowMinutes = 30
	note := svc.replyGroupContext("G1", "只有当前问题")
	if note == nil {
		t.Fatal("没有背景时也必须给出看不到的注记")
	}
	text := note.TextContent()
	for _, want := range []string{"没有拿到本群其他成员的消息", "看不到", "不要用无关的旧会话顶替"} {
		if !strings.Contains(text, want) {
			t.Fatalf("看不到注记缺少 %q:\n%s", want, text)
		}
	}

	// 只有当前这一条 @ 消息时同样算"没有背景", 不能把它自己当背景。
	svc.cfg.Bot.MasterID = "1"
	svc.recordGroupMsgFrom("G2", "user", "3", "旁观者", "只有我自己这句")
	only := svc.replyGroupContext("G2", "只有我自己这句")
	if strings.Contains(only.TextContent(), "只有我自己这句") {
		t.Fatalf("当前问题被重复注入: %s", only.TextContent())
	}
}

type capturedModelRequest struct {
	Messages []Message `json:"messages"`
}

// 端到端: 未 @ 的群消息不进回复、但要进上下文；@ 时请求里能看到别人说了什么，
// 且注入块位于历史之后、不写会话库。shouldRespond 没有被放宽。
func TestNonMentionedGroupMessageEntersContextWithoutTriggeringReply(t *testing.T) {
	s := groupPolicyFixture(t)
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai mention on"))
	if !s.groupAIEnabled("10") {
		t.Fatal("群 AI 未启用")
	}
	seededSession(t, s, "10")

	// 未 @ 的群消息: Handle 必须返回 false(不触发回复), 但进 recent 缓冲。
	if s.Handle(context.Background(), s.bot, securityEvent("3", "10", "群里在聊流浪地球2")) {
		t.Fatal("未 @ 的群消息触发了回复(shouldRespond 被放宽)")
	}
	s.recentMu.Lock()
	buffered := len(s.recentMsgs["10"])
	s.recentMu.Unlock()
	if buffered != 1 {
		t.Fatalf("未 @ 的群消息没有进入上下文缓冲: %d", buffered)
	}

	requests := make(chan capturedModelRequest, 4)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req capturedModelRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests <- req
		completeText(w, "我也觉得太空电梯那段不错")
	})

	ev := securityEvent("3", "10", "你怎么看")
	ev.Mentioned = true
	if !s.Handle(context.Background(), s.bot, ev) {
		t.Fatal("@ 消息没有被处理")
	}
	var req capturedModelRequest
	select {
	case req = <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("没有向模型发起请求")
	}
	if len(req.Messages) < 4 {
		t.Fatalf("请求消息太少: %d", len(req.Messages))
	}
	histAt, bgAt, questionAt := -1, -1, -1
	for i, m := range req.Messages {
		if strings.Contains(m.TextContent(), "HISTORY-BOT-一") {
			histAt = i
		}
		if strings.Contains(m.TextContent(), "群里在聊流浪地球2") {
			bgAt = i
			if m.Role != "system" {
				t.Fatalf("群聊背景应以 system 注入, got %s", m.Role)
			}
		}
		if strings.Contains(m.TextContent(), "你怎么看") {
			questionAt = i
		}
	}
	if histAt < 0 {
		t.Fatal("历史消息没有进入请求")
	}
	if bgAt < 0 {
		t.Fatal("未 @ 的群消息没有进入 @ 回复的上下文")
	}
	if !(histAt < bgAt && bgAt < questionAt) {
		t.Fatalf("顺序必须是 历史 < 群聊背景 < 当前问题, got %d/%d/%d", histAt, bgAt, questionAt)
	}
	if req.Messages[questionAt].Role != "user" {
		t.Fatal("最后的问题不是 user")
	}

	// 注入块不落库: 会话里只有本轮问题与回复，没有群聊背景。
	cur, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range cur.Messages {
		if strings.Contains(m.Content, "群里在聊流浪地球2") || strings.Contains(m.Content, "群聊最近消息") {
			t.Fatalf("注入块被写进会话: %q", m.Content)
		}
	}
}

// ④ 的测试: 构造"上下文里没有被指代内容"的场景。可控模型只有在
// (a) 请求里确实带有上下文纪律、(b) 注记明确说看不到 两项都满足时才回
// 询问句; 少任何一项就"编"。断言最终发出的是询问句 —— 删掉规则或注记，
// 这条就会变红。
func TestMissingReferentLeadsToAdmissionNotFabrication(t *testing.T) {
	s := groupPolicyFixture(t)
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai on"))
	s.HandleControl(context.Background(), s.bot, securityEvent("1", "10", "/ai mention on"))
	// 旧会话里有一段与当前群聊无关的内容(Ori): 它必须在历史里，
	// 但不能被当成"当前话题"的依据。
	ses, err := s.session.GetCurrent("group", "10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.session.Append(ses.ID, []session.Message{
		{Role: "user", Content: "ORI-OLD 上次我们聊过 Ori 这个游戏"},
		{Role: "assistant", Content: "ORI-OLD-REPLY 是的，Ori 的画面很美"},
	}, 0); err != nil {
		t.Fatal(err)
	}

	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		var req capturedModelRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		all := ""
		for _, m := range req.Messages {
			all += m.TextContent() + "\n"
		}
		hasRule := strings.Contains(all, "=== 上下文纪律 ===") && strings.Contains(all, "禁止用无关的旧会话")
		hasAbsence := strings.Contains(all, "没有拿到本群其他成员的消息") && strings.Contains(all, "看不到")
		if hasRule && hasAbsence {
			completeText(w, "我看不到群里其他人刚才说了什么，你指的是哪件事？")
			return
		}
		// 规则或"看不到"事实缺失时，模拟模型拿旧会话顶上。
		completeText(w, "Ori 是个很美的游戏，我觉得值得一玩")
	})

	ev := securityEvent("3", "10", "你怎么看")
	ev.Mentioned = true
	if !s.Handle(context.Background(), s.bot, ev) {
		t.Fatal("@ 消息没有被处理")
	}
	var reply string
	deadline := time.After(5 * time.Second)
	for reply == "" {
		select {
		case msg := <-s.bot.Sender.(*securitySender).sent:
			if strings.Contains(msg, "看不到") || strings.Contains(msg, "Ori") {
				reply = msg
			}
		case <-deadline:
			t.Fatal("没有发出回复")
		}
	}
	if !strings.Contains(reply, "看不到") || strings.Contains(reply, "Ori") {
		t.Fatalf("缺上下文时没有走询问/承认, 而是: %q", reply)
	}
}

// 注入块的体积上限: 默认 15 条是实测选的。这里用 15 条 60 字的中文消息
// (接近真实群聊长度)测一次, 防止以后有人把条数调大却不知道每轮多花多少 token。
func TestReplyGroupContextStaysWithinTokenBudget(t *testing.T) {
	svc, _ := prefixFixture(t)
	svc.cfg.AI.GroupContextLimit = 15
	svc.cfg.AI.GroupContextWindowMinutes = 30
	now := svc.currentTime()
	for i := 0; i < 15; i++ {
		seedRecent(svc, "G1", recentMsg{
			role: "user", sender: "2", name: "阿强",
			content: strings.Repeat("群里的一段中文发言内容", 5), // 约 55 字
			at:      now.Add(-time.Duration(15-i) * time.Minute),
		})
	}
	note := svc.replyGroupContext("G1", "当前问题")
	tokens := estimateTokens(note.TextContent())
	t.Logf("默认 15 条/30 分钟的注入块: %d 字符, 约 %d token", len([]rune(note.TextContent())), tokens)
	if tokens > 1200 {
		t.Fatalf("注入块 %d token 过大, 挤占历史预算", tokens)
	}
}

type intakeTestSender struct {
	*transportTestSender
	facts core.GroupIntake
}

func (s *intakeTestSender) DescribeGroupIntake() core.GroupIntake { return s.facts }

// 能力自述必须按 intent 实际状态给出"收得到/收不到/未知"，
// 未知就说未知；这一行同样不许出现随调用变化的数字(B15 前缀纪律)。
func TestRuntimeSelfDescriptionReportsGroupMessageIntake(t *testing.T) {
	cases := []struct {
		name  string
		owner core.Sender
		want  []string
	}{
		{"已声明且就绪并收到过", &intakeTestSender{transportTestSender: &transportTestSender{kind: "SDK"}, facts: core.GroupIntake{Declared: true, Ready: true, Received: true}},
			[]string{"未 @ 的群消息: 收得到", "本进程已实际收到过未 @ 的群消息"}},
		{"未声明", &intakeTestSender{transportTestSender: &transportTestSender{kind: "SDK"}, facts: core.GroupIntake{Declared: false}},
			[]string{"未 @ 的群消息: 收不到"}},
		{"已声明且就绪但没收到过", &intakeTestSender{transportTestSender: &transportTestSender{kind: "SDK"}, facts: core.GroupIntake{Declared: true, Ready: true}},
			[]string{"未 @ 的群消息: 未知", "管理端「接收所有消息」开关"}},
		{"已声明但未就绪", &intakeTestSender{transportTestSender: &transportTestSender{kind: "SDK"}, facts: core.GroupIntake{Declared: true, Ready: false}},
			[]string{"未 @ 的群消息: 未知"}},
		{"适配层未声明", &transportTestSender{kind: "SDK"},
			[]string{"未 @ 的群消息: 未知（适配层未声明"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, _ := selfDescriptionService(t, c.owner)
			prompt := svc.systemPrompt(&session.Session{Mode: ModeWork, GroupID: "G1"})
			for _, want := range c.want {
				if !strings.Contains(prompt, want) {
					t.Fatalf("自述缺少 %q:\n%s", want, prompt)
				}
			}
			line := promptLine(prompt, "- 未 @ 的群消息:")
			if line == "" {
				t.Fatal("缺少未 @ 群消息自述行")
			}
			if regexp.MustCompile(`\d`).MatchString(line) {
				t.Fatalf("该行出现了数字, 会让前缀随消息数变化: %q", line)
			}
		})
	}
}
