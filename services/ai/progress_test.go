package ai

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestProgressFactsNameToolAndEstimate(t *testing.T) {
	fact := describeToolActivity("run_command", map[string]interface{}{"command": "go test ./..."})
	for _, want := range []string{"run_command", "go test ./...", "预计"} {
		if !strings.Contains(fact, want) {
			t.Fatalf("播报事实缺少 %q: %q", want, fact)
		}
	}
	secret := describeToolActivity("run_command", map[string]interface{}{
		"command": `curl -H "Authorization: Bearer sk-abcdef1234567890" https://example.com`,
	})
	if strings.Contains(secret, "sk-abcdef") || !strings.Contains(secret, "已隐藏") {
		t.Fatalf("疑似凭据被播报出去: %q", secret)
	}
}
