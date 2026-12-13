package ai

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/core"
)

type progressClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *progressClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *progressClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTrackerForTest(send func(context.Context, string) error, group bool, clock *progressClock) *progressTracker {
	return &progressTracker{
		send:     send,
		group:    group,
		after:    time.Hour,
		throttle: 8 * time.Second,
		max:      3,
		groupMax: 1,
		started:  clock.Now(),
		now:      clock.Now,
		stopCh:   make(chan struct{}),
	}
}

func TestProgressTrackerRespectsMaxAndThrottle(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	var sentAt []time.Time
	tracker := newTrackerForTest(func(_ context.Context, _ string) error {
		sentAt = append(sentAt, clock.Now())
		return nil
	}, false, clock)

	for i := 0; i < 10; i++ {
		tracker.ToolStarted(context.Background(), "run_command", map[string]interface{}{"command": "go test ./..."})
		tracker.waitIdle() // 本用例断言发送时间间隔，需让每条真的发完再推进时钟。
		clock.Add(9 * time.Second)
	}
	if len(sentAt) != 3 {
		t.Fatalf("10 个慢工具应被上限/节流压到 3 条, got %d", len(sentAt))
	}
	for i := 1; i < len(sentAt); i++ {
		if gap := sentAt[i].Sub(sentAt[i-1]); gap < 8*time.Second {
			t.Fatalf("两条播报间隔 %v < 8s", gap)
		}
	}
}

func TestProgressTimerBroadcastsWhenNothingHappened(t *testing.T) {
	clock := &progressClock{t: time.Now()}
	got := make(chan string, 4)
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		got <- text
		return nil
	}, false, clock)
	tracker.after = 10 * time.Millisecond
	tracker.start()
	defer tracker.Stop()

	select {
	case text := <-got:
		if !strings.Contains(text, "【进度】") || !strings.Contains(text, "已进行") {
			t.Fatalf("计时器播报缺少程序事实: %q", text)
		}
	case <-time.After(time.Second):
		t.Fatal("后台计时器到点后没有播报")
	}
}

func TestProgressFailureBypassesThrottleButHonorsMax(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	var texts []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		texts = append(texts, text)
		return nil
	}, true, clock)
	tracker.throttle = time.Hour

	if ok, _ := tracker.Note(context.Background(), "准备跑 go test"); !ok {
		t.Fatal("第一条普通播报应发送")
	}
	// 普通播报会被 1 小时节流挡住；失败播报必须绕过。
	tracker.ToolFinished(context.Background(), "run_command", "操作被拒绝: 用户拒绝")
	tracker.ToolFinished(context.Background(), "run_command", "工具执行失败: exit status 1")
	tracker.ToolFinished(context.Background(), "run_command", "工具执行失败: 再来一次")
	tracker.waitIdle()

	if len(texts) != 3 {
		t.Fatalf("失败播报应绕过节流且不超过 max=3, got %d: %+v", len(texts), texts)
	}
	if !strings.Contains(texts[1], "被拒绝") {
		t.Fatalf("审批拒绝没有播报: %q", texts[1])
	}
	if !strings.Contains(texts[2], "执行失败") {
		t.Fatalf("工具失败没有播报: %q", texts[2])
	}
}

func TestProgressFactsDescribeActionWithoutToolIdentifier(t *testing.T) {
	fact := describeToolActivity("run_command", map[string]interface{}{"command": "go test ./..."})
	for _, want := range []string{"正在运行命令", "go test ./...", "预计"} {
		if !strings.Contains(fact, want) {
			t.Fatalf("播报事实缺少 %q: %q", want, fact)
		}
	}
	// 这条断言是 B11 的新要求: 动作名可以说, 工具标识符不能说。
	if strings.Contains(fact, "run_command") {
		t.Fatalf("播报把工具名 %q 当成了人话: %q", "run_command", fact)
	}
	if !progressTextLeaks(`qq_send_message [succeeded]: 消息已发送到当前会话。`) {
		t.Fatal("黑名单没有拦住实录中的工具日志形态")
	}
	if progressTextLeaks(fact) {
		t.Fatalf("正常动作播报被误判成工具日志: %q", fact)
	}
	secret := describeToolActivity("run_command", map[string]interface{}{
		"command": `curl -H "Authorization: Bearer sk-abcdef1234567890" https://example.com`,
	})
	if strings.Contains(secret, "sk-abcdef") || !strings.Contains(secret, "已隐藏") {
		t.Fatalf("疑似凭据被播报出去: %q", secret)
	}
}

// 所有自动播报路径都必须过同一张黑名单。这里把慢工具、计数阈值、
// 失败/拒绝、模型补话全部跑一遍, 逐条对生成文本做正则断言。
func TestProgressBroadcastTextNeverContainsToolLogs(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	var texts []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		texts = append(texts, text)
		return nil
	}, false, clock)
	tracker.throttle = 0
	tracker.max = 100 // 本测试要覆盖所有播报路径, 不让上限提前截断
	tracker.groupMax = 100

	tracker.ToolStarted(context.Background(), "run_command", map[string]interface{}{"command": "go test ./..."})
	clock.Add(time.Second)
	tracker.ToolStarted(context.Background(), "opencode_task", map[string]interface{}{"task": "修复登录态"})
	clock.Add(time.Second)
	tracker.ToolStarted(context.Background(), "browser", map[string]interface{}{"action": "open", "url": "https://example.com"})
	clock.Add(time.Second)
	tracker.ToolStarted(context.Background(), "desktop_screenshot", nil)
	clock.Add(time.Second)
	tracker.ToolStarted(context.Background(), "qq_send_message", map[string]interface{}{"message": "消息已发送"})
	tracker.ToolFinished(context.Background(), "qq_send_message", "消息已发送到当前会话。")
	clock.Add(9 * time.Second)
	tracker.ToolStarted(context.Background(), "custom_build_tool", nil) // 第 5 次, 触发计数播报
	tracker.ToolFinished(context.Background(), "run_command", "工具执行失败: exit status 1")
	tracker.ToolFinished(context.Background(), "run_command", "操作被拒绝: 用户拒绝")
	if ok, _ := tracker.Note(context.Background(), "准备跑 go test 和 go vet"); !ok {
		t.Fatal("正常补话应播报")
	}
	if ok, _ := tracker.Note(context.Background(), "qq_send_message [succeeded]: 消息已发送到当前会话。"); ok {
		t.Fatal("模型把工具日志抄回来时不应播报")
	}
	tracker.timerTick()
	tracker.waitIdle()

	if len(texts) == 0 {
		t.Fatal("测试场景没有产生任何播报, 断言会空跑")
	}
	for _, text := range texts {
		if progressTextLeaks(text) {
			t.Fatalf("播报正文命中工具日志黑名单: %q", text)
		}
	}
}

// 实录形态: 本轮只调了 qq_send_message。既没有值得说的进度, 也不许
// 把工具执行结果当播报。这里同时锁住"不播报"策略。
func TestOnlyOutputToolProducesNoBroadcast(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	var texts []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		texts = append(texts, text)
		return nil
	}, true, clock)

	tracker.ToolStarted(context.Background(), "qq_send_message", map[string]interface{}{"message": "消息已发送"})
	tracker.ToolFinished(context.Background(), "qq_send_message", "消息已发送到当前会话。")
	if ok, _ := tracker.Note(context.Background(), "消息已发送到当前会话。"); ok {
		t.Fatal("只调了输出工具时不应有任何播报")
	}
	if len(texts) != 0 {
		t.Fatalf("只调了 qq_send_message, 却发出了 %d 条播报: %+v", len(texts), texts)
	}
}

// ---- ② 播报写回本轮会话历史 ----

// 发出去的播报必须落进模型下一轮真正读到的历史里, 并且带明确标记。
func TestSentProgressIsWrittenIntoSessionHistory(t *testing.T) {
	s := securityFixture(t)
	s.cfg.Progress = core.ProgressConfig{AfterSeconds: 3600, ThrottleSeconds: 0, MaxPerTurn: 3, GroupMaxPerTurn: 3}
	ev := securityEvent("3", "", "跑测试")
	ses, err := s.session.GetCurrent("private", "", "3", "")
	if err != nil {
		t.Fatal(err)
	}
	run, duplicate, err := s.session.BeginRun(ses.ID, "", "跑测试")
	if err != nil || duplicate {
		t.Fatalf("准备本轮 run 失败: duplicate=%v err=%v", duplicate, err)
	}
	ctx := core.WithEvent(context.Background(), ev)
	ctx = context.WithValue(ctx, runContextKey{}, run)
	ctx, tracker := s.startProgress(ctx, ev)
	if tracker == nil {
		t.Fatal("播报器没有启动, 断言会空跑")
	}
	if ok, note := tracker.Note(ctx, "已跑完 12 个包"); !ok {
		t.Fatalf("正常播报应发送: %s", note)
	}
	tracker.Stop() // 等“发送成功→落历史”完成后再读会话

	stored, err := s.session.Get(ses.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Messages) == 0 {
		t.Fatal("会话历史为空")
	}
	last := stored.Messages[len(stored.Messages)-1]
	if last.Role != "assistant" || !strings.Contains(last.Content, progressHistoryMark) {
		t.Fatalf("播报没有以带标记的 assistant 消息落历史: %+v", last)
	}
	if !strings.Contains(last.Content, "已跑完 12 个包") {
		t.Fatalf("历史里的播报正文不对: %q", last.Content)
	}

	found := false
	for _, m := range s.buildContextMessages(stored, "") {
		if strings.Contains(m.TextContent(), "已跑完 12 个包") && strings.Contains(m.TextContent(), progressHistoryMark) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("下一轮 messages 里看不到自己播过的进度")
	}
}

// 四条抑制分支都不许把正文写进历史, 发送条数与历史条数必须一致。
func TestSuppressedProgressNeverEntersHistory(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	var sent, history []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		sent = append(sent, text)
		return nil
	}, false, clock)
	tracker.record = func(text string) error {
		history = append(history, text)
		return nil
	}
	tracker.throttle = time.Hour
	tracker.max = 2
	tracker.groupMax = 2

	if tracker.emit(context.Background(), "run_command [succeeded]: 消息已发送", false) {
		t.Fatal("命中黑名单的正文不应发送")
	}
	if len(history) != 0 {
		t.Fatalf("被黑名单拦掉的播报进了历史: %+v", history)
	}

	if !tracker.emit(context.Background(), "【进度】已完成第一步", false) {
		t.Fatal("第一条正常播报应发送")
	}
	if len(history) != 1 {
		t.Fatalf("发送成功的播报没有落历史: %+v", history)
	}

	if tracker.emit(context.Background(), "【进度】第二步", false) {
		t.Fatal("节流窗口内不应发送")
	}
	if len(history) != 1 {
		t.Fatalf("被节流拦掉的播报进了历史: %+v", history)
	}

	clock.Add(time.Hour)
	if !tracker.emit(context.Background(), "【进度】执行失败", true) {
		t.Fatal("失败播报应绕过节流")
	}
	if len(history) != 2 {
		t.Fatalf("失败播报没有落历史: %+v", history)
	}
	if tracker.emit(context.Background(), "【进度】再来一次", true) {
		t.Fatal("配额用完不应发送")
	}
	if len(history) != 2 {
		t.Fatalf("被配额拦掉的播报进了历史: %+v", history)
	}

	tracker.Stop()
	if tracker.emit(context.Background(), "【进度】停止之后", true) {
		t.Fatal("Stop 之后不应发送")
	}
	if len(history) != 2 {
		t.Fatalf("Stop 之后的播报进了历史: %+v", history)
	}
	if len(sent) != len(history) {
		t.Fatalf("发送条数与历史条数不一致: sent=%d history=%d", len(sent), len(history))
	}
}

// 群聊配额用完时既不发也不落历史(普通播报受 group_max_per_turn 限制)。
func TestGroupQuotaSuppressesBothSendAndHistory(t *testing.T) {
	clock := &progressClock{t: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	var sent, history []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		sent = append(sent, text)
		return nil
	}, true, clock)
	tracker.record = func(text string) error {
		history = append(history, text)
		return nil
	}
	tracker.throttle = 0
	tracker.max = 3
	tracker.groupMax = 1

	if !tracker.emit(context.Background(), "【进度】群里的第一条", false) {
		t.Fatal("第一条群播报应发送")
	}
	if tracker.emit(context.Background(), "【进度】群里的第二条", false) {
		t.Fatal("群配额用完不应发送")
	}
	if len(sent) != 1 || len(history) != 1 {
		t.Fatalf("群配额用完应既不发送也不写历史: sent=%d history=%d", len(sent), len(history))
	}
}

// ticker goroutine 与工具线程并发 emit: 历史条数正确、顺序与发送顺序一致、无重复。
func TestConcurrentProgressHistoryKeepsSendOrder(t *testing.T) {
	clock := &progressClock{t: time.Now()}
	var mu sync.Mutex
	var sent, history []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		time.Sleep(200 * time.Microsecond) // 放大“正在发送”的窗口
		mu.Lock()
		sent = append(sent, text)
		mu.Unlock()
		return nil
	}, false, clock)
	tracker.record = func(text string) error {
		mu.Lock()
		history = append(history, text)
		mu.Unlock()
		return nil
	}
	tracker.throttle = 0
	tracker.max = 64
	tracker.groupMax = 64

	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if !tracker.emit(context.Background(), fmt.Sprintf("【进度】并发任务 %02d", i), false) {
				t.Errorf("第 %d 条并发播报被误拦", i)
			}
		}(i)
	}
	wg.Wait()

	if len(sent) != n || len(history) != n {
		t.Fatalf("并发播报条数不对: sent=%d history=%d want=%d", len(sent), len(history), n)
	}
	seen := map[string]bool{}
	for i := range sent {
		if sent[i] != history[i] {
			t.Fatalf("历史顺序与发送顺序不一致: #%d sent=%q history=%q", i, sent[i], history[i])
		}
		if seen[history[i]] {
			t.Fatalf("历史重复写入: %q", history[i])
		}
		seen[history[i]] = true
	}
}
